# Home Native v2

Home Native lets a program find inference nodes on its local network and use
them without configuration, the way a smart-home controller finds devices.
Any server can be a node: an embedding service, a speech recognizer, a
language model. The protocol has four layers.

| Layer | Purpose |
|---|---|
| Discovery | Find node endpoints with DNS-SD, static addresses, or a broker. |
| Description | Ask a node what it offers, and watch for changes. |
| Invocation | Run one operation through a contract-neutral envelope. |
| Trust | Planned: pair with a node before sending it private data. |

The envelope ([`home_native.proto`](../../proto/home_native/v2/home_native.proto))
is meant to stay frozen. A node's work is a set of **offerings**. Each
offering pairs one **contract** with one model. A contract is a versioned
document that fixes the request and response content of one kind of
operation; the [contract registry](contracts.md) lists them. Adding a model or
a kind of work adds offerings or contracts and leaves the envelope unchanged.

## Discovery

A node advertises the DNS-SD service type `_homenative._tcp` on the local
link. The instance name is the node's name, and the SRV target and port lead
to its gRPC endpoint. TXT records are not required, and a client must not
make decisions based on them: only the node descriptor decides what a node
offers. Clients can also take static endpoints or the endpoints that a broker
publishes. Endpoints currently serve gRPC over plaintext HTTP/2.

## Description

`Describe` returns a `NodeDescriptor`. With `watch` set, the stream stays open,
and the node sends a complete descriptor after each change. A descriptor
replaces the previous one; there are no deltas.

- `instance_id` identifies one node process. A restart produces a new ID, and
  its generations start over.
- `generation` increases with each change within an instance. A client
  ignores a descriptor whose generation is not newer than the one it holds for
  the same instance.
- `protocol_version` is `2.<minor>`. A client uses a node only when it
  supports the major version. Minor versions only add.
- `offerings` lists only what the node can serve at this moment. A model that
  is still loading, or that has failed, has no offerings.

A client that loses the watch stream treats the node's offerings as gone until
it receives a new descriptor.

## Invocation

`Invoke` is a bidirectional stream that performs exactly one operation.

The client sends:

1. A first message with `header` set, and optionally the start of the body.
2. Further messages with only `body`.
3. A half-close.

The node replies with:

1. A first message with `header` set. It may also carry the first item.
2. Further messages, each with one body item.
3. The end of the call, with status `OK` or an error.

The request header names the `contract`. Optionally it also names a `model`
(an ID, and optionally a revision), the body's `content_type`, and `params`,
a JSON object that the contract defines. Without a model, the node uses its
default offering for the contract. The response header names the model that
served the request, so a client can always tell which model produced a result.

The request body is the concatenation of every message's `body`, unless the
contract defines request items. A client can split a large body across
messages to stay within transport message limits; the SDK uses 1 MiB parts.
Each response message carries one item. The contract defines whether a
response has exactly one item, or a sequence of them, such as streamed events
or audio chunks.

To stop an operation, the client cancels the call. The node then stops work
on it. Each operation is one call, so the call's gRPC status is the
operation's outcome; there is no second error channel.

## Errors

| Status | Meaning | Client action |
|---|---|---|
| `INVALID_ARGUMENT` | Malformed header, parameters, or body, or a body over `max_body_bytes`. | Do not retry. |
| `NOT_FOUND` | The node does not offer the contract or the selected model. | Refresh the descriptor; do not retry here. |
| `UNAVAILABLE` | The model or node cannot serve right now, for example while stopping. | Retry on another node. |
| `RESOURCE_EXHAUSTED` | The node's queue is full. | Retry on another node or back off. |
| `UNIMPLEMENTED` | The contract is offered, but this request uses a feature that the node lacks. | Do not retry here. |
| `INTERNAL` | The model failed while running. | Treat as a failure of this request. |

A client retries only operations whose request it can replay. When a node
has begun returning response items, the client does not retry the operation.

## Health

Nodes implement the standard `grpc.health.v1.Health` service. The service
name `home_native.v2.HomeNative` reports `SERVING` while the node lists at
least one offering.

## Selection

Selection is the client's job, and the nodes take no part in it. To choose a
node for a request, a client:

1. Considers nodes whose current descriptor lists an offering for the
   contract.
2. Keeps offerings that match the requested model ID and, if one is given,
   the revision.
3. Keeps offerings whose attributes include every requested key and value,
   for example `embedding.space`.
4. Without a model or attribute constraint, prefers offerings marked
   `is_default`.
5. Skips a node whose `max_body_bytes` is smaller than the body, and keeps
   one offering per node, a `gpu` one when the node has it.
6. Tries `gpu` offerings before the others. Within each device class, it
   prefers nodes with fewer of its own calls in flight, and rotates among
   nodes that are equally loaded. The remaining nodes are fallbacks for a
   request that a node rejects before answering.

Vectors are comparable only when their `embedding.space` values are equal. A
client that searches an existing index constrains selection to that index's
space instead of relying on defaults.

### Common attributes

These offering attributes may appear on an offering of any contract. No
contract redefines them.

| Attribute | Values | Meaning |
|---|---|---|
| `exec.device` | `gpu` or `cpu` | The device class that runs the model. An offering without it counts as `cpu`. |

## Versioning

The protocol version and contract versions change independently. A protocol
minor version may add fields or RPCs that older peers can ignore. A contract
major version, the number after the `/` in its ID, changes when a request or
response stops being compatible. Within a major version, a contract may add
optional JSON fields, and readers ignore fields they do not know. A node can
offer several majors of one contract at once.

## Trust

Version 2.0 has no authentication or encryption. Run nodes only on networks
whose devices you trust. Field 3 of `NodeInfo` is reserved for a node identity
key. Pairing will let a client pin that key on first use or with a pairing
code, and endpoints will move to TLS that is bound to the key.
