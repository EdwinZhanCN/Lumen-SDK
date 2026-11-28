# Lumen SDK

Lumen SDK 是 Lumilio/Lumen 体系中的 Go 数据平面客户端。它负责发现推理节点、建立 gRPC 连接、通过带内描述验证协议兼容性，并按契约路由推理请求。

核心包：

- `pkg/homenative` 与 `proto/home_native/v2`：Home Native v2 客户端与协议。节点通过 `Describe` 声明 offering（契约 + 模型 + 属性），客户端按契约、模型和属性（如 `embedding.space`）选择节点，通过 `Invoke` 调用。协议见 [docs/home-native/protocol.md](docs/home-native/protocol.md)，契约注册表见 [docs/home-native/contracts.md](docs/home-native/contracts.md)。Lumilio Photos 与 Lumi 使用这一版。
- `contracts` 与 `pkg/homenative/conformance`：契约的机器可读文件（请求体类型、参数和响应的 JSON Schema、属性），以及按协议和契约检查运行中节点的一致性检查；命令行入口是 `cmd/hn-conformance`，用法见 [契约注册表](docs/home-native/contracts.md#conformance)。
- `pkg/discovery`：mDNS（DNS-SD）、静态地址及可选 Broker 的地址发现；发现结果不携带兼容性结论。Home Native 节点广播 `_homenative._tcp`。
- `pkg/client`、`pkg/types` 与 `proto`（`home_native.v1`）：旧版 Lumen Hub 的 v1 客户端、任务、Tensor 和 gRPC 数据平面契约。
- `proto/lumi/control/v2`：Lumi 控制面（由 Lumi 拥有 proto）的生成代码，供 Desktop 监督 Lumi 进程。
- `pkg/hostbroker` / `cmd/lumen-hostd`：可选的发现兼容桥，仅用于应用无法直接使用局域网发现的场景。

## Home Native v2

```go
c, err := homenative.NewClient(config.DiscoveryConfig{MDNSEnabled: true}, logger)
if err != nil {
    log.Fatal(err)
}
if err := c.Start(ctx); err != nil {
    log.Fatal(err)
}
defer c.Close()

embedding, err := c.EmbedText(ctx, "a red bicycle", homenative.Selector{
    Attributes: map[string]string{homenative.AttrEmbeddingSpace: "siglip2-base-patch16-224/v1"},
})
```

`Describe` 是节点能力的唯一来源；mDNS TXT 不携带必需信息。健康检查使用 `grpc.health.v1`，服务名 `home_native.v2.HomeNative`。

## 运行边界（v1）

默认部署路径是应用直接通过 mDNS 或静态地址发现 Hub。发现层只回答“节点在哪里”；连接可用性来自 gRPC，协议与任务能力只来自 Hub 的 capability RPC。mDNS TXT 和 Host Broker 都不能声明节点兼容或可执行哪些任务。

```text
address discovery
      ↓
gRPC transport state
      ↓
StreamCapabilities
      ↓
protocol compatibility + task capabilities
      ↓
task-aware picker
```

```go
cfg := config.DefaultConfig()
c, err := client.NewLumenClient(cfg, logger)
if err != nil {
    log.Fatal(err)
}
if err := c.Start(ctx); err != nil {
    log.Fatal(err)
}
defer c.Close()

resp, err := c.Infer(ctx, req)
```

## 开发

项目使用 [Task](https://taskfile.dev/) 管理开发和发布命令，请先安装 `task`。

```sh
task ci            # 依赖校验 + gofmt check + vet + race tests
task build         # compile SDK packages
task proto-check   # local proto lint/generated-code check
task proto-verify  # additionally compare with the pinned remote wire baseline
```

## 可选 Host Broker

Host Broker 不是默认或推荐的发现路径；应用应优先直接使用 mDNS 或静态地址。对于 Docker Desktop 等无法直接执行局域网发现的环境，可以将它作为兼容桥。它只转发节点标识、地址和描述性元数据，不代理推理 payload，也不转发任务或协议权威信息。

Release tag 会继续发布 Linux、macOS 和 Windows 的预编译 `lumen-hostd` 产物；也可以从源码构建：

```sh
task hostd-build
task hostd-run
```

维护者可以在发 tag 前本地验证完整发布产物：

```sh
task release VERSION=vX.Y.Z
task tag VERSION=vX.Y.Z # push tag 并触发 GitHub Release
```

SDK tag 同时用作源码版本、协议基线和对应 `lumen-hostd` 二进制发行版本。
