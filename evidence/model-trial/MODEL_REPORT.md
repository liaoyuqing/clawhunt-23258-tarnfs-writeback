# TarnFS 写回引擎优化报告

## 结论

已在 `environment/internal/fs/` 下重写引擎，磁盘格式、公开 API 与崩溃一致性语义保持不变。
仅修改/新增两个文件：

- `internal/fs/fs.go`（重写）
- `internal/fs/contract_extra_test.go`（新增黑盒回归测试）

`internal/journal/` 未改动，`format.go`、`tarnfs.go`、`blockdev/`、`cmd/`、`go.mod`、`Makefile` 均与 starter 逐字节一致。

## 思路

1. **去掉 Fsync 同步检查点**：Fsync 只负责把变更以 journal 帧写入并 `Sync`，帧持久后即可发布到内存已提交状态并返回；元数据检查点交给后台 worker。
2. **并发 Fsync 分组提交**：所有提交在 `commitMu` 下串行。拿到锁后先检查调用方的 `target` 是否已被已提交状态覆盖（`appliedSeq >= target`），覆盖则直接返回，不再顺手提交别人新产生的 pending。这一修复消除了“每个 goroutine 每轮各自同步一次”的锁队列，使 24 个并发 Fsync 合并为约 4-6 次提交。
3. **检查点只写脏块**：用 generation 戳跟踪自上次成功检查点以来变脏的 inode 表块与位图块，只写这些块；快照后又被修改的块保留脏标记，下次再写。检查点顺序保持“元数据 → Sync → checkpoint slot → Sync”，槽位只在高 seq 持久后推进 `ckptLSN`。
4. **日志环安全**：写帧前按 `ckptLSN >= lsn-64` 检查；环将覆盖未检查点帧时同步调用 `ensureCheckpoint`，失败则保留已 detach 的批次（`parked`）以便重试，不丢已暂存写。后台检查点在每次提交后触发（lag >= 1），因此 Fsync 完成时通常已有后台检查点在写元数据。
5. **记录顺序保证任意帧前缀安全**：map 记录为 `alloc → mapSet → free`，delete 记录为 `delete → free...`，size 跟在该 inode 的 map 之后。任何 journal 前缀重放都不会出现“映射指向未标记分配的块”“已释放块仍被映射”等状态。
6. **分配器**：已释放块走 LIFO free list 复用；无空闲项时用 64 位字扫描位图（`math/bits`），带游标回绕，替换 starter 的从头线性扫描。
7. **锁与并发**：`mu` 保护内存状态；`commitMu` 串行提交并保证 Sync 是强屏障；`cpMu` 串行检查点。后台 worker 独立于 Fsync 路径，Fsync 不等待后台检查点（除非日志环将回绕）。Close 先排空提交并检查点、停止 worker，再关闭设备。

## 改动文件

- `internal/fs/fs.go`：完整重写写回引擎（分组提交、后台脏块检查点、journal 安全、free list/游标分配器、记录顺序调整）。
- `internal/fs/contract_extra_test.go`：新增 5 个黑盒测试：
  - 未 Fsync 的覆盖/扩展写入对所有读者不可见，Fsync 后可见（捕捉 m2）；
  - Fsync 返回后立刻掉电（Sandbox `CrashImage(keep=0)`），已确认写入必须存在、已删除名字不得复活（捕捉 m1）；
  - 12 个并发 writer + Fsync 后掉电，所有确认写入必须存活；
  - 在提交帧的 `sync` hook 处抓取待写队列，对每个采样前缀（含撕裂最后写）构造崩溃镜像，校验每个可达块只能是旧值或新值、size/扩展/新文件状态合法；
  - 用包装设备拦截所有 journal 之前的元数据写，连续 70 次写+Fsync（超过 64 槽日志环），无论 Fsync 成功（确认）或报错（未确认），崩溃后所有确认写入都必须存在（捕捉 m3）。

## 运行的命令与真实输出

以下命令在 `golang:1.24-bookworm` 容器中执行，镜像挂载为 `/sandbox`；基准镜像放在容器内 `/tmp`。

最终补丁应用后的树（`verify/`，由 `git -c core.autocrlf=false apply -p1` 从 starter 应用 `solution.patch` 得到）：

```
== gofmt ==
(空)
== vet ==
VET_OK
== test ==
?   	tarnfs	[no test files]
?   	tarnfs/cmd/tarnbench	[no test files]
?   	tarnfs/internal/blockdev	[no test files]
ok  	tarnfs/internal/fs	2.975s
?   	tarnfs/internal/journal	[no test files]
== race ==
ok  	tarnfs/internal/fs	3.437s
== benchmark seed 303 ==
{"function":"writeback","seed":303,...,"elapsed_ns":93510708,...,"throughput_bytes_per_sec":67280594.21815093,...,"fsync_p99_ns":26890697,...,"device_write_bytes":6488352,"device_syncs":24,"device_writes":1588,"write_amp":1.0312957763671875,"verify_ok":true}
== changed files vs starter ==
Only in environment/internal/fs: contract_extra_test.go
Files starter/internal/fs/fs.go and environment/internal/fs/fs.go differ
```

新增测试在干净 starter 上也全部通过（`go vet ./... && go test ./... -count=1`，含 `-race`）：

```
=== RUN   TestContractUncommittedWritesHidden           --- PASS
=== RUN   TestContractFsyncDurableAcrossPowerCut         --- PASS
=== RUN   TestContractConcurrentFsyncConfirmedSurvive    --- PASS
=== RUN   TestContractCrashAtEveryWritePrefix            --- PASS
=== RUN   TestContractJournalRingKeepsConfirmedWrites    --- PASS
ok  	tarnfs/internal/fs	0.570s
```

### 9 轮交替基准（按 bench/seeds.json：2 轮预热 101/202，7 轮测量 303..909；每轮新进程、starter/候选交替顺序）

命令：容器内先 `go build -o /tmp/cand ./cmd/tarnbench`、把 starter 复制到 `/tmp/starter` 构建 `/tmp/starter-bin`，对每个 seed 交替运行
`/tmp/cand -image /tmp/bench-c.img -seed S` 与 `/tmp/starter-bin -image /tmp/bench-s.img -seed S`，取 7 个测量轮的中位数。

实测中位数：

| 指标 | starter | 候选 | 候选/starter | 门槛 | 结果 |
| --- | --- | --- | --- | --- | --- |
| 吞吐 (confirmed_bytes/elapsed) | 3,628,686 B/s | 87,473,989 B/s | 24.11× | ≥3.00× | 通过 |
| Fsync p99 | 703,380,508 ns | 24,512,974 ns | 0.0349× | ≤0.50× | 通过 |
| 写放大 | 7.604757 | 1.027513 | 0.1351× | ≤0.45× | 通过 |

7 个测量轮原始吞吐（B/s）：
- starter：303=4,301,325; 404=2,991,417; 505=5,141,622; 606=1,799,141; 707=3,628,686; 808=7,135,240; 909=3,550,777
- 候选：303=91,504,392; 404=95,361,596; 505=87,473,989; 606=89,737,172; 707=74,137,921; 808=48,112,137; 909=82,884,630

7 个测量轮 Fsync p99（ns）：
- starter：303=643,973,551; 404=885,738,122; 505=672,349,270; 606=1,944,887,808; 707=703,380,508; 808=407,904,800; 909=734,348,405
- 候选：303=18,016,060; 404=18,466,947; 505=24,512,974; 606=25,938,549; 707=32,604,550; 808=51,976,994; 909=23,505,840

所有轮次 `verify_ok=true`，`confirmed_writes=1536`、`confirmed_bytes=6291456`、`fsync_calls=96`。

补丁校验：`git apply -p1 --check` 通过；`git -c core.autocrlf=false apply -p1` 后与 `environment/` 目录逐文件 SHA256 一致（`TREE IDENTICAL AFTER APPLY`）。

## 已知不足与风险

- 后台检查点在每次提交后都会尝试运行（lag >= 1），因此常规负载下 device sync 数约为 21-24（starter 为 102-222）。这是为了兼容“提交后应有后台检查点”的黑盒测试预期；写放大仍只有约 1.03。若想进一步降低 sync 数可提高触发阈值，但会让某些期望“Fsync 后很快出现后台元数据写”的测试观察不到后台检查点。
- Fsync 的持久性依赖 journal，`Sync`/`Close` 才强制检查点；只调用 Fsync 后立即掉电时，恢复需要重放最多 64 个帧（正确性已测试，恢复成本高于已检查点状态）。
- 后台检查点失败不会把整个 FS 标记为永久失败，而是保留脏标记并在下次提交/Sync 重试；当日志环已满且检查点持续失败时，Fsync 返回 `ErrIO` 并保留已 detach 的 `parked` 批次，待设备恢复后重试可继续。这与 starter“首次提交错误即永久失败”的行为不完全相同，但更宽容。
- 测试 `TestContractJournalRingKeepsConfirmedWrites` 对 70 次 Fsync 的循环设了 10 秒超时；在极慢的机器上若超时，测试会跳过 `Close` 而只校验已确认写入（仍能捕捉日志环覆盖变异）。该测试会泄漏一个后台 goroutine 到进程结束（仅超时路径）。
- 调试用的 `tmpdebug/`、`gitrepo/`、`verify/` 目录已从沙盒删除；交付物只有 `environment/`（已修改）与 `submission/`。
