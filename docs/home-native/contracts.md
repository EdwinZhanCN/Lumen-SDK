# Home Native contract registry

A contract fixes the request and response content of one kind of operation.
The [protocol](protocol.md) carries contracts without interpreting them. An
ID takes the form `<namespace>.<name>/<major>`.

Each `hn` contract also has a machine-readable file,
[`contracts/<id>.json`](../../contracts/), for example
`contracts/hn.ocr/1.json`. It gives the request body kind (`text` or
`image`), the parameters and the response item as JSON Schema, and the
attributes with the format of their values. The file and this page define the
contract together, and tests check that the registry table, the examples
below, and the SDK's result types agree with the files.

| Namespace | Owner |
|---|---|
| `hn` | This registry: vendor-neutral operations. |
| `openai`, `anthropic` | Mirrors of a vendor's HTTP API, carried verbatim. |
| Any other | The organization that defines the contract, for example `lumen`. |

## Conventions

- **Parameters.** `params` is a JSON object. A node rejects a parameter it
  does not know with `INVALID_ARGUMENT`, because an ignored parameter would
  silently change the result.
- **JSON responses.** Readers ignore fields they do not know. A contract may
  add optional fields within its major version.
- **Images.** The body is one encoded image whose type is in the offering's
  `accepts`. Coordinates are pixels of the decoded image as stored: the
  origin is the top-left corner, and EXIF orientation is not applied. Senders
  that care about orientation send upright pixels.
- **Confidences** are numbers from 0 to 1. A **point** is an `[x, y]` pair.
- **Embeddings.** An embedding is a JSON array of numbers, together with the
  `space` that produced it. The `embedding.space` attribute of an offering
  names its space, and `embedding.dim` gives the vector length in decimal.
  Two vectors are comparable only when their spaces are equal. A model that
  offers text and image embeddings in the same space produces cross-modal
  vectors.
- **Common attributes.** Besides the attributes each contract lists, any
  offering may carry the protocol's
  [common attributes](protocol.md#common-attributes), such as `exec.device`.
  [`contracts/common.json`](../../contracts/common.json) lists them in the
  same format as a contract file's attributes.

## Registered contracts

| Contract | Operation |
|---|---|
| [`hn.embed.text/1`](#hnembedtext1) | Text to embedding. |
| [`hn.embed.image/1`](#hnembedimage1) | Image to embedding, with optional scores. |
| [`hn.classify.image/1`](#hnclassifyimage1) | Image to ranked labels. |
| [`hn.face.recognize/1`](#hnfacerecognize1) | Image to faces with embeddings. |
| [`hn.ocr/1`](#hnocr1) | Image to text regions. |
| [`openai.embeddings/1`](#openaiembeddings1) | OpenAI `POST /v1/embeddings`. |

### `hn.embed.text/1`

- **Body:** UTF-8 text, `text/plain; charset=utf-8`.
- **Parameters:** none.
- **Response:** one `application/json` item.

```json
{"embedding": [0.0123, -0.0456], "space": "siglip2-base-patch16-224/v1"}
```

- **Attributes:** `embedding.space` and `embedding.dim` (required).

### `hn.embed.image/1`

- **Body:** one image.
- **Parameters:** none.
- **Response:** one `application/json` item. `scores` holds named scalars
  that the model computes with the embedding.

```json
{"embedding": [0.0123], "space": "siglip2-base-patch16-224/v1", "scores": {"aesthetic": 5.21}}
```

- **Attributes:** `embedding.space` and `embedding.dim` (required).
  `image.scores` is a comma-separated list of the score names that the
  offering returns.

### `hn.classify.image/1`

- **Body:** one image.
- **Parameters:** `top_k`, an integer from 1 to 100. The default is 5.
- **Response:** one `application/json` item. The labels are in descending
  score order.

```json
{"labels": [{"label": "Cardinalis cardinalis", "score": 0.91}], "label_set": "tol-core"}
```

- **Attributes:** `classify.domain` (required) names what the labels describe,
  for example `species`. `classify.label_set` (required) identifies the label
  vocabulary.

### `hn.face.recognize/1`

- **Body:** one image.
- **Parameters:** none.
- **Response:** one `application/json` item, with one entry for each detected
  face.

```json
{
  "faces": [{
    "box": {"x": 120.5, "y": 64.0, "width": 88.0, "height": 102.5},
    "confidence": 0.98,
    "landmarks": [[140.1, 100.2], [180.4, 99.8], [160.0, 122.3], [145.2, 140.9], [176.8, 140.5]],
    "embedding": [0.031]
  }],
  "space": "yunet-sface/v1"
}
```

- `landmarks` is optional. When present, it holds five points: two eyes, the
  nose tip, and two mouth corners, each pair ordered left to right in the
  image.
- **Attributes:** `embedding.space` and `embedding.dim` (required).

### `hn.ocr/1`

- **Body:** one image.
- **Parameters:** none.
- **Response:** one `application/json` item. Each `polygon` has at least four
  points, clockwise from the top-left corner of the text.

```json
{"regions": [{"text": "EXIT", "confidence": 0.97, "polygon": [[10, 12], [80, 12], [80, 40], [10, 40]]}]}
```

- **Attributes:** `ocr.languages` is a comma-separated list of BCP 47 tags.

### `openai.embeddings/1`

This contract mirrors [OpenAI's create-embeddings
endpoint](https://platform.openai.com/docs/api-reference/embeddings/create).

- **Body:** the HTTP request body, as `application/json`.
- **Response:** one `application/json` item, the HTTP response body.
- **Model:** the request header's model selects the offering. The `model`
  field of the body is informational, and the response's `model` is the ID
  of the model that served the request.
- **Encoding:** nodes support `encoding_format` values `float` and `base64`.
  A request for `dimensions` that the model cannot honor fails with
  `INVALID_ARGUMENT`.
- **Attributes:** `embedding.space` and `embedding.dim` (required).

## Vendor mirrors

An `openai.*` or `anthropic.*` contract carries a vendor's HTTP endpoint
unchanged, so a gateway can translate between it and the vendor's HTTP API
mechanically.

- The request body is the HTTP request body. A contract for a multipart
  endpoint states how its files and fields map onto the body and parameters.
- A non-streaming response is one item: the HTTP response body.
- A streaming response (`"stream": true`) has one item for each server-sent
  event: the event's `data` payload. OpenAI's terminal `[DONE]` sentinel is
  not an item; the end of the call marks the end of the stream.
- Errors are gRPC statuses. A gateway maps them to the vendor's error body.

These IDs are reserved until they are specified:

| Contract | Endpoint |
|---|---|
| `openai.chat.completions/1` | `POST /v1/chat/completions` |
| `openai.audio.transcriptions/1` | `POST /v1/audio/transcriptions` |
| `openai.audio.speech/1` | `POST /v1/audio/speech` |
| `anthropic.messages/1` | `POST /v1/messages` |

Vendor-neutral audio contracts, such as streaming recognition with partial
results (`hn.asr.transcribe/1`) and streaming synthesis
(`hn.tts.synthesize/1`), are planned in the `hn` namespace.

## Registering a contract

A contract entry states its ID, the request body and its content types, the
parameters, the response items and their schema, its attributes, and any
errors that it adds to the protocol's. A change that breaks a reader takes a
new major version, and nodes may offer the old and new majors side by side.

An `hn` contract needs:

1. A row in the registry table and a section with a JSON example here.
2. A contract file in `contracts/`.
3. A result type in `pkg/homenative` that decodes every field of the
   response schema.
4. Checks in `pkg/homenative/conformance` for the rules that a schema cannot
   state, such as the label order of `hn.classify.image/1`.

## Conformance

`hn-conformance` checks a running node against the protocol and these
contracts. It reads the descriptor and the health status, invokes every
offering of a registered contract with a sample body and validates the
response, and sends the malformed requests that the protocol says a node
rejects. It exits with status 1 when a check fails.

```sh
go run github.com/edwinzhancn/lumen-sdk/cmd/hn-conformance -addr 127.0.0.1:50051
```

Start the node with its models loaded, because a node lists only the
offerings that it can serve. The samples are a text string and two JPEG
files, a portrait for the face and other image contracts and a poster for
`hn.ocr/1`. Offerings of contracts without a contract file are skipped.
