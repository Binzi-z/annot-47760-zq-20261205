# 会务厅调度后端（Go）

把多个物理子厅（hall）拼成会场（venue/layout），处理带乐观版本的预约、取消与
"最早可用" 方案。核心修复了原系统**只查场地空闲、不查工人**导致两名互不相干的会场
被派给同一名布置工的缺陷。

## 领域模型与资源约束

- **Hall（物理子厅）**：最小不可分割资源，如 `a`、`b`、`c`。
- **Venue（会场/布局）**：一组子厅，布局名即子厅用 `+` 连接，如 `a+b` 占用 `a`、`b`。
- **Event（场次）**：占用某个会场的半开区间 `[start,end)`。
  - `confirmed`：已确认，固定在原时刻，不可移动/取消。
  - `pending`：预约产生，未到开始时刻可取消。
- **Changeover（有向换场）**：相邻两场之间按 `TransferSpec(from->to)` 执行的布置。
  每次换场同时是三类资源的占用：
  1. **物理子厅**：同时占用前后两个布局涉及子厅的**并集**，区间 `[start,end)`；
  2. **有资格工人**：必须有一名持有 spec 要求资格（如 `partition`）的工人；
  3. **移动时间**：同一工人先后在不同锚厅干活，两活之间的间隔必须不小于
     配置的有向 `travel` 分钟数；同厅为 0。
- **换场窗口**：由相邻两场共同夹出——起点不早于前场结束 `pred.End`，
  终点（含工时）不晚于后场开始 `succ.Start`，故可放开始分钟范围为
  `[pred.End, succ.Start - duration]`。
- **可挪动性**：开始分钟 `<= now` 的换场视为已开工，固定为硬约束；`> now` 的
  尚未开工，可在窗口内重新安排。

## 求解器（分钟小模型穷举）

`solver.go` 的 `Solve` 对一批换场做 DFS 分钟穷举：

- 逐任务（窗口最紧优先）枚举窗口内每个开始分钟、每名合格工人；
- 校验子厅并集不重叠、工人不重叠、跨锚厅移动时间满足；
- 每次被拒都记录一条去重的**具体资源约束边**
  （`HALL_BUSY` / `WORKER_BUSY` / `WORKER_QUALIFICATION` /
  `TRAVEL_TOO_TIGHT` / `SPEC_MISSING`），整批无解时原样上报；
- 择优顺序：**最早开场 → 重排换场数最少 → 锚厅厅号有序**。
  已存在换场若能保留在原分钟则不计入重排数（该分钟优先尝试）。
- 工人是**全局资源**：即便换场子厅与本次预约完全不相交，也会纳入同一批次，
  因此不会再出现跨会场的双重派工。

## 乐观并发（版本 + 方案摘要）

- 每次成功提交/取消使 `version` 自增。
- 预览返回 `version` 与 `planDigest`（具体换场方案的规范化 SHA-256）。
- 提交必须回传 `expectedVersion` 与 `planDigest`：
  - 版本不符 → `409 VERSION_CONFLICT`；
  - 版本相同但重算出的方案摘要变了（例如并发取消改变了邻接）→ 同样 `409`，
    要求重新预览。
- 取消会重建因邻接变化产生的**新换场**；被插入事件拆散、不再相邻的旧换场
  会作为溶解边删除，而不会指向错误的邻接对。

## HTTP 接口（直接对 `Handler.ServeHTTP` 发请求，测试用 `httptest`）

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/admin/load` | 按 fixture 形状装载世界（rooms/staff/sessions/transfers/travel/bookings） |
| POST | `/admin/seed` | 直接种一场（confirmed/pending）并排其换场 |
| POST | `/admin/bulk` | 批量追加无关场次（压测用，独立合成厅） |
| GET  | `/state` | 完整快照（厅/会场/工人/规格/移动/场次/换场/版本） |
| POST | `/bookings/preview` | 穷举最早可用开场与换场方案，返回版本与摘要；无解返回 409 + 约束边 |
| POST | `/bookings` | 提交，校验版本与摘要，成功 201 并落库 |
| POST | `/events/{id}/cancel` | 取消未开工的 pending 场次，重建新邻接换场 |

预览请求体示例：

```json
{ "venue": "a", "duration": 20, "earliest": 50, "latest": 120 }
```

提交请求体示例：

```json
{
  "venue": "a", "start": 50, "end": 70,
  "expectedVersion": 1,
  "planDigest": "<preview 返回的摘要>"
}
```

## 索引与规模

每个子厅维护按开始时间排序的场次/换场切片，碰撞与邻接查询走二分，
不做全表扫描。`TestHundredThousandUnrelatedSessions` 追加 10 万条独立合成厅
场次后，同一预约的换场方案保持不变、只触及原工作厅 a/b/c，单次预览在毫秒级完成。

## 运行

```sh
go test ./...        # 全部单测（含 10 万行压测、并发取消、移动时间、资源边上报）
go run ./cmd/server  # 启动 :8080 HTTP 服务
```
