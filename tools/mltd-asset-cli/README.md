# `mltd-asset-cli` 原生确定性工具

`mltd-asset-cli` 是资源生产流程中的可选 Go 辅助程序，负责可重复的文件哈希、本地内容寻址存储（CAS）、小对象 pack、生成物校验以及有边界的 R2 单步传输。它不是新的生产流水线，也不替代 Python producer。

该模块位于 `tools/mltd-asset-cli`，使用 `go 1.24`，只依赖 Go 标准库，不包含第三方 Go module。默认资源生产、解析、翻译和发布事务仍由现有 Python 脚本编排。

## 兼容性与职责边界

Python 端通过 `scripts/asset_cli_backend.py` 按需调用本程序。原命令、参数、清单格式和 Python 回退实现继续有效。

Go 侧负责：

- 流式 SHA-256 与大小计算；
- 不可变本地 CAS 写入、去重和既有对象校验；
- 将已校验的小对象确定性组合为不可变 pack；
- 本地 generated release 与 mirror 的只读校验；
- R2 inventory/diff 规划；
- 单次 R2 HTTP 操作与流式批量下载；
- 只生成删除计划、不执行删除的 `r2-prune-plan`。

Python 侧继续负责：

- `generated/<asset-version>/manifest.json`、`checksums.txt`、保留版本和发布证明的事务编排；
- 跨版本复用、审计图片覆盖包、legacy overlay 和 producer 额外输出；
- 稳定 tar/gzip 构建缓存、缓存分片、清单提交顺序与失败回滚策略；
- R2 endpoint 配置、重试、Class A/Class B 计数和预算门禁；
- `prune --apply` 的实际删除与删除后复核；
- UnityPy、Pillow、ASTC/纹理处理、OCR、LLM 调用、文字/歌词/图片提取和所有现有 producer extras。

Go 工具不会接管 UnityPy、Pillow、ASTC、LLM，也不会重写 Python 的清单、tar/gzip 或发布事务。

## 构建

在仓库根目录执行。Windows 原生构建：

```powershell
go -C tools/mltd-asset-cli build -trimpath -o bin/mltd-asset-cli.exe ./cmd/mltd-asset-cli
```

Linux amd64 构建：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go -C tools/mltd-asset-cli build -trimpath \
  -o bin/mltd-asset-cli ./cmd/mltd-asset-cli
```

Windows PowerShell 交叉构建 Linux 文件：

```powershell
$env:CGO_ENABLED = "0"
$env:GOOS = "linux"
$env:GOARCH = "amd64"
go -C tools/mltd-asset-cli build -trimpath -o bin/mltd-asset-cli ./cmd/mltd-asset-cli
Remove-Item Env:CGO_ENABLED, Env:GOOS, Env:GOARCH
```

模块本地测试可执行：

```bash
go -C tools/mltd-asset-cli test ./...
```

Windows 可执行文件放在 `tools/mltd-asset-cli/bin/mltd-asset-cli.exe` 时，Python 适配器可自动发现；Linux 可执行文件对应 `tools/mltd-asset-cli/bin/mltd-asset-cli`。

## Python 中的后端选择

现有 Python CLI 不需要改名或增加必需参数。`scripts/asset_cli_backend.py` 使用环境变量选择实现：

| `MLTD_ASSET_BACKEND` | 行为 |
| --- | --- |
| `auto`（默认） | 依次尝试显式 `MLTD_ASSET_CLI`、模块内 `bin/`、`PATH`。都找不到时使用原 Python 实现。 |
| `python` | 强制使用 Python，不检查 Go 二进制。 |
| `go` | 必须使用 Go。二进制不可用或调用失败时直接报错。 |

`MLTD_ASSET_CLI` 用于显式指定可执行文件。显式路径不存在、`MLTD_ASSET_BACKEND=go` 但二进制缺失，或在已选择 Go 后出现执行/协议错误，均不会静默切回 Python。`MLTD_ASSET_BACKEND` 不是 `auto`、`python`、`go` 时同样直接失败。

示例（路径均为占用位）：

```powershell
$env:MLTD_ASSET_BACKEND = "auto"
$env:MLTD_ASSET_CLI = "./local-fixtures/bin/mltd-asset-cli.exe"
python scripts/assets_generated_index.py --help
```

```bash
MLTD_ASSET_BACKEND=auto \
MLTD_ASSET_CLI=./local-fixtures/bin/mltd-asset-cli \
python scripts/r2_release_storage.py --help
```

选中 Go 后，本地哈希、CAS、pack 和校验通过 `serve` 模式复用一个子进程，每行传递一个 JSON 请求。进程由锁串行访问，在 Python 退出时关闭；可执行文件或进程身份变化时重建。R2 调用使用独立的短期 Go 进程，保持 Python 既有 ThreadPool 的并发，并在调用结束后回收。Python 负责业务统计、重试和预算；`r2-request` 与 `r2-batch` 在 Go 侧每次执行一次有界 HTTP 操作。

## 命令行协议

普通命令从标准输入读取一个 JSON **arguments 对象**：

```text
mltd-asset-cli <command> < arguments.json
mltd-asset-cli <command> --request arguments.json
```

`--request` 文件内容仍是 arguments 对象，不是完整 envelope。所有命令都拒绝未知字段、额外尾随 JSON 和超过 16 MiB 的请求。

`serve` 从标准输入逐行读取完整 envelope，并逐行输出响应：

```json
{"command":"hash-files","arguments":{"paths":["./local-fixtures/alpha.bin"],"workers":1}}
```

成功响应：

```json
{"ok":true,"result":{"example":true}}
```

失败响应：

```json
{"ok":false,"error":{"kind":"validation","message":"human-readable failure"}}
```

退出码：`0` 表示成功，`1` 表示执行或业务失败，`2` 表示命令行用法错误。`serve` 遇到无效行会返回 validation envelope 并继续处理下一行。

## 本地 dummy fixture

下面只使用相对路径。Windows PowerShell：

```powershell
New-Item -ItemType Directory -Force ./local-fixtures | Out-Null
[IO.File]::WriteAllText("./local-fixtures/alpha.bin", "alpha fixture", [Text.UTF8Encoding]::new($false))
[IO.File]::WriteAllText("./local-fixtures/bravo.bin", "bravo fixture", [Text.UTF8Encoding]::new($false))
```

Linux：

```bash
mkdir -p ./local-fixtures
printf %s 'alpha fixture' > ./local-fixtures/alpha.bin
printf %s 'bravo fixture' > ./local-fixtures/bravo.bin
```

这两个文件的 SHA-256 分别是：

```text
alpha.bin  03b18229f6451ca7a74996322723f731198494e4cab170865c2ec44dcbae83c1
bravo.bin  17b3ef37c5c6504097a2d310860bbbda6654cde2b7befa90272bc46a416c398b
```

创建 `./local-fixtures/hash-files.request.json`：

```json
{
  "paths": [
    "./local-fixtures/alpha.bin",
    "./local-fixtures/bravo.bin",
    "./local-fixtures/alpha.bin"
  ],
  "workers": 2
}
```

执行：

```text
mltd-asset-cli hash-files --request ./local-fixtures/hash-files.request.json
```

结果按输入顺序返回，包括重复路径；`workers` 缺省为 `8`，有效范围是 `1..64`。哈希在 256 KiB 缓冲区中流式完成，并检查文件在读取期间是否变化。

## 本地确定性命令

### `cas-put`

参数：

```json
{
  "root": "./local-fixtures/cas",
  "source": "./local-fixtures/alpha.bin"
}
```

对象写入 `objects/sha256/<digest>`。空文件会被拒绝；相同字节再次写入会去重；目标路径已存在但字节哈希不符时会报 corruption，不会覆盖。旧版 `objects/sha256/<digest-prefix>/<digest>` 仅在校验通过后采用。

### `pack-build`

参数：

```json
{
  "sources": [
    {
      "digest": "03b18229f6451ca7a74996322723f731198494e4cab170865c2ec44dcbae83c1",
      "path": "./local-fixtures/alpha.bin",
      "size": 13
    },
    {
      "digest": "17b3ef37c5c6504097a2d310860bbbda6654cde2b7befa90272bc46a416c398b",
      "path": "./local-fixtures/bravo.bin",
      "size": 13
    }
  ],
  "out_dir": "./local-fixtures/packs",
  "limits": {
    "max_member_bytes": 262144,
    "target_bytes": 1048576
  }
}
```

`max_member_bytes` 最大为 256 KiB，`target_bytes` 最大为 1 MiB，两者必须为正值，并且 `max_member_bytes <= target_bytes`。只打包大小大于 0 且不超过成员上限的对象；少于两个 eligible 对象时返回空结果。成员先按 digest 排序，pack 是这些成员字节的确定性串接，pack 名为整个 pack 的 SHA-256。结果中的 pin 为 `[pack_digest, byte_offset]`。

### `generated-verify`

参数：

```json
{
  "root": "./local-fixtures/generated-store",
  "asset_version": "100"
}
```

只读检查指定 release 的 `manifest.json`、`checksums.txt`、对象路径和 SHA-256，不修文件、不查询远端。现有 manifest 没有必需的对象大小字段，因此该命令不提供声明大小比对。返回 `asset_version`、`ok`、`checked_objects`、`failures` 和 `notes`。

本地 generated 校验保留 Python 的兼容规则：checksum 引用集合按 digest 核对，读取对象时要求 manifest 声明的 exact flat/legacy 路径存在。它不把每个 checksum 行的路径与 manifest 路径作一对一证明；mirror 校验另行要求 checksum 的 exact object_path 匹配。生产的 manifest/checksums 配对仍由 Python writer 写入、读回复核并回滚。历史空对象在只读校验中仍可验证，新的 `cas-put` 拒绝空文件。

### `mirror-validate` 与 `mirror-verify`

`mirror-validate` 接收 `document`、`asset_version` 和可选的 `expected_head_commit`，返回本地清单问题数组；Git 祖先关系仍由 Python sync 层验证。

`mirror-verify` 接收同一 `document`、本地 `root` 与 `checksums_text`，返回缺失对象、哈希不符、checksum 不符、未列对象和问题列表的只读报告。

## R2 单步与批量操作

R2 命令没有命令行 secret flag。`token` 可放在标准输入的 arguments 中，或留空并设置 `R2_PUBLISH_TOKEN` 环境变量；优先使用本地 secret 注入，避免把凭据写进 shell 历史或仓库。endpoint 由调用方在 arguments 中给出；Go CLI 不提供默认真实 endpoint。

fixture 示例中的 endpoint 使用保留的 `.invalid` 域名，只展示请求形状，不会指向真实服务：

```json
{
  "endpoint": "https://publisher.example.invalid",
  "key": "objects/sha256/03b18229f6451ca7a74996322723f731198494e4cab170865c2ec44dcbae83c1",
  "path": "./local-fixtures/r2/alpha.bin",
  "put": false
}
```

`r2-request` 是单次 metered 操作：

- `put=true` 从普通文件流式上传，并核对本地哈希、远端 response 的 SHA-256 和大小；
- `put=false` 下载到临时文件，核对 Content-Length 和 SHA-256 后原子替换目标；
- inventory 使用 `inventory?prefix=objects/sha256/`，也接受 `packs/sha256/` 和 `build-cache/sha256/`；
- 只接受三类不可变哈希键，没有 delete 路由。

`r2-diff` 接收本地 `sources`、远端 `inventory` 和 `workers`，先验证本地文件哈希/大小，再给出 `upload`、`skipped` 与字节统计。`r2-sync` 在显式调用时会列举 `objects/sha256/` inventory 并用有界 worker 队列流式上传缺少对象。

`r2-batch` 的每个 item 必须给出 `digest`、`size`、`path`：

```json
{
  "endpoint": "https://publisher.example.invalid",
  "items": [
    {
      "digest": "03b18229f6451ca7a74996322723f731198494e4cab170865c2ec44dcbae83c1",
      "size": 13,
      "path": "./local-fixtures/r2-batch/alpha.bin"
    },
    {
      "digest": "17b3ef37c5c6504097a2d310860bbbda6654cde2b7befa90272bc46a416c398b",
      "size": 13,
      "path": "./local-fixtures/r2-batch/bravo.bin"
    }
  ]
}
```

批量下载限制为 **1–32 个对象**，声明总大小最多 **4 MiB**。响应元数据必须先与请求完全一致，随后按顺序流式读取每个对象；每个 SHA-256、长度和尾随字节都校验通过后，临时文件才原子安装。下载或校验阶段任一失败时，已有的目标文件不会被替换。大于 4 MiB 的对象应使用独立的 `r2-request` 流式操作。

endpoint 必须是 HTTPS；仅 localhost/loopback fixture 可用 HTTP。URL 不接受 userinfo、query 或 fragment，HTTP 重定向不会跟随。Python 的 `NativeTransport` 在这些单步 Go 操作外继续保留原有重试、预算与计数。

## prune 计划

`r2-prune-plan` 只接收已由 Python 装配好的保留版本、保留 key 集合和 inventory：

```json
{
  "versions": ["100"],
  "keep": [],
  "inventory": {
    "objects/sha256/03b18229f6451ca7a74996322723f731198494e4cab170865c2ec44dcbae83c1": 13
  }
}
```

Go 会拒绝非数字版本、非法 key、负大小和“计划保留但 inventory 中不存在”的状态，返回排序后的 `remove_keys` 与 `report`。`report.applied` 始终为 `false`，该命令不会发送 DELETE。

旧 Python CLI 的 `prune --apply` 行为保持不变：实际删除、共享 CI 锁、网关验收前置条件和删除后复核仍由 `scripts/r2_release_storage.py` 负责。普通 `prune` 仍只预览。

## 验证边界

本工具提供离线和 fixture 级确定性校验，不构成真实 Cloudflare/R2 部署验收，也不提供性能或账单改善统计。生产发布仍需现有 Python 事务、CI 锁、Worker 健康检查、逐字节线上验收和维护者审核。
