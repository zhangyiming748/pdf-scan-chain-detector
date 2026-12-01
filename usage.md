# 使用说明（usage）

## 快速开始

在仓库根目录执行一条命令即可：

```bash
go run main.go -dir <PDF目录路径>
```

流程自动完成：

1. 递归扫描目录（含全部子目录）下的 PDF；
2. 逐个检测分类（原生矢量 / 一次扫描 / 打描后打印二次扫描）；
3. 控制台**直接列出可疑文件**（判定为二次打印 `scanned-reprint` 且置信度 ≥ 0.70 的文件）；
4. 可疑文件数达到阈值（默认 ≥ 1）时，自动生成 **Report.html** 报告，列出每个可疑文件的路径、可疑页码、置信度和检出特征。

示例输出：

```
可疑文件（扫描→打印→二次扫描，置信度 ≥ 0.70）: 2 个
  1. D:\材料\合同A.pdf
     可疑页 [1, 3]，最高置信度 0.95
  2. D:\材料\证明B.pdf
     可疑页 [1]，最高置信度 0.95

达到阈值（2/1），报告已生成: Report.html
```

> 注意：命令是 `go run main.go`（带 `.go` 后缀），或 `go run .`，`go run main` 会报错。

## 参数

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-dir` | 必填 | 要扫描的根目录（含子目录） |
| `-threshold` | `1` | 可疑文件数达到该阈值才生成报告 |
| `-min-conf` | `0.70` | 可疑文件的最低置信度 |
| `-report` | `Report.html` | 报告输出路径（HTML，浏览器打开） |
| `-json` | 不导出 | 额外导出完整逐页结果为 JSON |
| `-workers` | `4` | 并发分析数 |

常用组合：

```bash
# 可疑文件 ≥ 5 个才出报告，且只认高置信度
go run main.go -dir D:\材料 -threshold 5 -min-conf 0.85

# 报告写到指定位置，同时导出 JSON
go run main.go -dir D:\材料 -report D:\报告\核查.html -json D:\报告\raw.json
```

## 编译成独立 exe（免安装分发）

```bash
go build -o Report.exe .
Report.exe -dir <目录>        # 参数与 go run 完全一致
```

生成的 `Report.exe` 是单文件，可直接拷到其他 Windows 机器运行（无需安装 Go）。

## 判定类型

| 标记 | 含义 |
|---|---|
| `native-vector` | 原生电子 PDF（矢量文本/图形，无扫描环节） |
| `scanned-once` | 原件直接一次扫描 |
| `scanned-reprint` | **可疑**：扫描 → 打印 → 再次扫描（检出半调网点） |
| `mixed(...)` | 多页混合类型（含 reprint 时计入可疑） |
| `error` | 解析失败（损坏/加密等） |

判定为技术辅助核验，输出为概率/置信度，需人工复核，不可单独作为合规或司法结论。

## 关于 testdata/gen/main.go

仓库里有两个 `main.go`，**不是重复**：

- 根目录 `main.go` —— 检测主程序（你运行的这个）；
- `testdata/gen/main.go` —— 测试样本生成器，只用来造三类样本 PDF 供验证：

```bash
go run ./testdata/gen     # 在 testdata/samples/ 下生成 native/once/reprint 三个样本
go run main.go -dir testdata/samples   # 用样本验证检测效果
```

日常使用不需要碰它；它会随仓库一起提交（`*.pdf` 忽略规则只忽略生成出来的样本，不忽略这个生成器源码）。

## 局限性

1. 打印/扫描设备质量极高、网点极弱时置信度会下降；
2. 原件本身即打印件时无法区分；
3. PS 去网点、降噪等后期处理会干扰特征；
4. 不同设备/纸张/DPI 会改变特征分布；
5. 不校验数字签名、哈希、水印（那是另一套体系）。
