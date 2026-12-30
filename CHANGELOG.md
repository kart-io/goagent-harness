# 变更记录

## 未发布

## v0.1.2 - 2026-12-30

- 修复 `background`、`preset`：后台子工作在重启或 `Resume` 后不再带有发起时绑定的 `Principal` 与 `AuthorityScope`，可以调用发起者被禁止的工具；读过的不可信内容也不再计入父 Agent 的污点，写操作因此免审批。现在二者随记录保存并恢复（`Record.Authority`、`Record.Taint`，新增 `background.TrackTaint`）。对宿主的影响：
  - 带污点的结果不再写进 `NotifyHandle` 的通知，用状态查询工具取回；自己投递通知的宿主须检查 `Notice.Taint`。
  - `Resume` 的 ctx 中的身份与值不再传给子工作。
  - 升级前创建的记录没有身份，按未绑定运行；依赖权限范围的宿主须先等后台工作结束或终止它们。
- 修复 `preset`：Claude Code 钩子授权后，Agent 改写钩子脚本即可在沙箱外执行命令。现在直接执行的工作区脚本按内容计入授权摘要，并在每次执行前核对。引用了工作区脚本的项目需要重新授权一次。
- 修复 `tools/coding`：写入后、linter 运行期间崩溃时改动没有进入 `ChangeJournal`，重启后结束前验证会漏掉它。现在写入前先记录。
- 修复 `sandbox/sshsandbox`：等待打开 SSH 会话时取消，随后才打开的会话没有关闭，一直占用远端的 `MaxSessions`，累积后同一连接再也开不出会话。现在关闭它，之后才归还并发名额。
- 修复 `eval/swebench`：官方镜像中文件名含中文等非 ASCII 字符的未跟踪文件会混进补丁，导致补丁应用失败；`-verify test` 的检查脚本在 macOS 自带的 bash 3.2 上语法错误，检查必然失败。
- 修复 `sandbox/sshsandbox` 的文件边界与写入。`sandbox-runner` 的配置有新增字段，**升级时要在远端重新安装它并更新 `RunnerSHA256`**：
  - 路径中含换行时可以读、写、删实例目录外的文件。
  - 写入途中取消或断线，会用收到的一部分内容覆盖原文件。现在核对长度后才替换，原文件不变。
  - 经过指向 `.git` 的链接可以改写受保护的内容；`Resolve` 现在与 `LocalFS` 一致，返回真实路径。
  - 读 FIFO 会一直卡住并占用会话；读取没有大小上限。现在拒绝非普通文件，单个文件最多 256 MiB。
  - 写入目录误报成功，写入链接会把链接换成普通文件。现在前者报错，后者写入目标；`Remove` 删除链接本身。
  - 写入和删除报告成功后没有同步磁盘，远端掉电可能丢失或变成空文件。现在与 `LocalFS` 一样，同步内容和所在目录后才返回。
  - 有不可读的子目录时 `Walk` 整个失败；顺序与 `fs.SkipDir` 的语义现在与 `LocalFS` 一致。
  - 一次卡住的拨号会让其他调用无法取消，`Close` 也要等它。
  - 新增 `Config.HostKeyAlgorithms`：known_hosts 只记了主机的部分密钥时用来限定协商的算法。
- 修复 `sandbox` 按键执行（`CommandSupervisor` 与 SSH）：
  - 命令已成功但留下 `setsid` 后台进程时，要等到超时并误报 `TimedOut`；超时后也收不到结果。现在命令退出后最多再等一秒输出。
  - `CancelKeyed` 在没有停掉命令时也报告成功。现在无法确认时返回 `ErrUnconfirmed`。
  - `Timeout` 不大于 0 时直接报错，此前命令会被很快强杀。
  - 输出写满时丢失超时标记。
- 修复 `sandbox`、`tools/coding`：输出超过上限被截断时没有标记 `Truncated`，模型会把它当成完整输出。
- 修复 `sandbox`：命令已回收、进程号被系统复用后，清理可能误杀无关的进程组。
- **行为变更** `sandbox`：Landlock 的 `Report.Enforcement` 一律为 `partial`。Landlock 没有约束 `chmod`、`chown`、`utime` 的能力，命令能改工作区外自己拥有的文件的权限和时间，此前在内核 6.12 以上误报为 `full`。要求 `full` 的宿主会开始拒绝 Landlock，应改用 Bubblewrap；在这类主机上恢复旧会话可能因隔离契约变化被拒绝。
- 测试：`sandbox/sshsandbox` 补进程内 SSH 服务端用例（会话被拒、并发上限、保活断线、握手超时）与真实 OpenSSH 的文件系统用例；`eval/swebench` 补离线流水线用例（审计 E-03）。
- 依赖升级到 GoAgent `v0.90.0`（经 v0.83.0 至 v0.89.1），破坏性变更与迁移见 GoAgent 的变更记录。对 harness 宿主的影响：
  - **升级前先完成或取消在途的持久运行**：部分日志键与意图格式已改变，恢复旧运行可能报意图冲突，远端调用可能重新发送。
  - 压缩时，模型还没读过的工具结果连同它的调用原样保留；摘要正文自带 `[附注]` 标记时，其后的内容在下次压缩中不再丢失。
  - 持久存储的写入可能返回 `durable.ErrCommitIncomplete`，表示写入已生效但后续步骤失败。宿主应重新读取状态，不要按未写入处理。
  - 使用 Ollama 且未指定模型时，默认模型由 `llama2` 改为 `llama3.1`，须先拉取该模型。
- 新增 `preset.Approval.FullArgs`：参数超过 4 KiB 被截断时携带全文，宿主可直接交给审批人查看，不必再从别处取回参数核对。此前宿主只有前缀与摘要，往往只能拒绝（审计 H-12）。全文会随后台记录与通知保存。升级前已在等待的审批没有该字段。
- CI 新增 `govulncheck`，Go 固定为 1.27.5。

## v0.1.1 - 2026-12-28

- **破坏性**：依赖升级到 GoAgent `v0.82.1`（经 v0.80.0、v0.81.0、v0.82.0），迁移映射见 GoAgent 的变更记录。对 harness 宿主的影响：
  - **v0.82 起远端工具默认按 `DangerHigh` 处理**（默认授权兜底，G-17）：preset 的 `mcp` 组件装配的 MCP 工具在没有审批人时被拒绝。宿主信任自己配置的服务时，须在 `Host.Dispatch.MetadataOverrides` 为各工具（含别名后的名字）确认风险等级，或提供审批人。
  - **v0.82 起持久执行中的非只读工具必须带 `CallID`**（写工具默认 fail-closed，D-04）：缺 `CallID` 时直接报错，不再退回独立前缀；`subagent` 前台委派同样。
  - **v0.82 起 Agent 实例终身绑定单一会话**（K-15）：规划角色工厂若给 Agent 配置了与调用上下文不同的 `Identity.SessionID`，调用会返回冲突。需要各角色独立会话时，让工厂返回的 `Runnable` 在调用前用 `tools.WithSessionID` 把上下文会话改为角色会话；否则角色共用 scope 的会话日志。
  - 纯对话并入统一执行循环（K-01）：纯对话轮的持久操作 ID 由 `model/answer/0` 改为 `model/turn/0`。
  - `planning` 的规划与审查角色工具显式声明只读（`MetadataOverrides`），与文档约定“工厂只提供只读工具”一致；此前带记忆污点的运行在没有审批人时会被“非只读工具需审批”拒绝。
  - `effects.Queue.Run` 与 `background.Manager.Run` 在运行锁丢失时停止并返回含 `durable.ErrLeaseLost` 的错误；宿主自行实现的 `durable.Store` 须按新的 `Lock` 签名实现。记录锁在读取状态时丢失也按同样方式停止；`Queue.Run` 因内部错误收尾时，被打断的执行留在 `running` 由下次启动判定，不再记为失败重试。
  - 带工具且不限轮数（`BuilderRunner`、`PlanningBuilderFactory` 传 0）现在返回 `KindInvalidConfig`，须设置正数轮数。
  - `Dispatcher` 不再采信工具自报的只读与可并发。preset 装配的编码、技能、溢出读取、任务工作区与子 Agent 状态查询工具由 harness 确认，宿主在 `Host.Dispatch.MetadataOverrides` 里的同名登记优先。MCP 工具、宿主追加的工具，以及直接把 `tools/coding` 装进自己的 `Dispatcher` 或 `builder.Spec.Tools` 的宿主，须自行登记覆盖。

## v0.1.0 - 2026-12-25

首个版本，依赖 GoAgent `v0.79.1`。以下为发版前累计的变更。

- 后台审批的 `preset.Approval` 新增 `ArgsBytes` 与 `ArgsDigest`（完整参数的长度与 SHA-256），参数被截断时宿主可据此核对全文（审计 H-12）；文档写明前台委派中断后整体重跑、长任务用后台（审计 H-11）。
- **破坏性**：`planning` 的图状态版本升到 `planning-state-v2`，`Config` 新增 `ConfirmPlan`、`MaxPlanRounds`（影响策略摘要），`State` 新增 `PlanRounds`、`PlanApproval`。**升级前须跑完或放弃全部在途的持久规划运行。**
- 新增可选的计划确认门（审计 H-03、H-05）：`Config.ConfirmPlan` 开启后，每个计划修订在执行前等待宿主回答 `plan/confirm/<n>`：批准（绑定目标摘要、修订号与计划摘要）、附意见拒绝（交规划器重规划）或提交修订稿（经 `AdoptPlan` 校验，不耗重规划额度，需再次确认）。`select` 在没有匹配批准时拒绝分配。默认关闭，行为不变。
- 新增写任务返工（审计 H-04）：`Member.Reworkable`（仅写成员）与 `Assignment.Reworkable`、`Assignment.ReviewNotes`。声明后写任务的 `retry` 审查可再执行一次（新尝试，最多一次），上一次审查的问题以限长（16 条、每条原因 256 字节、合计 4 KiB）的结构化意见带入；只读任务的重试同样带上意见。未声明的写成员行为不变。
- 文档：`planning` 写明“一个仓库同一时间只跑一个写入型 run”，并行须各用独立检出与 `Host.Root`；成员冲突只按声明的资源在同一波次内比较（审计 H-06）。
- **行为变更**：linter 失败后的撤销改为条件撤销（审计 H-13）。文件在写入之后被改动（外部进程写入、或 linter 自行改写）时不再用旧内容覆盖，保留现状并以 `tools.Rejected` 告知模型“未撤销”，改动记录与 `Revert` 不受影响；新建文件被改动后同样不删除。新增 `coding.WithLinterRewrites()`，保留原来的无条件撤销行为（会覆盖 linter 运行期间其他写入者的改动）。依赖“linter 自行改写后仍整体撤销”的宿主须加上该选项。

- 新增 `coding.ChangeJournal`、`coding.FileChangeJournal`、`coding.WithChangeJournal` 与 `preset.Host.ChangeJournal`（审计 H-02）：持久化经写入类工具改动过的文件清单，重启后 `Workspace.Changes` 仍报告重启前的改动，`verify-before-stop` 不再因进程重启而跳过。未设置日志时行为不变（重启后记录清空）。日志只存路径与是否新建，重启前的改动不能 `Revert`（`Revert` 把它们作为错误报告并保留在 `Changes` 中）；`run_command` 对文件的改动仍不在记录内。
- 新增 `scripts/check_api_compat.sh` 与 CI 作业 `API 兼容检查`（审计 H-07）：以最近的 tag 为基线，用 `apidiff` 检查根模块导出 API，出现不兼容变更时失败；PR 带 `breaking-change` 标签或设 `ALLOW_BREAKING=1` 放行。仓库尚无 tag 时跳过，首个 tag 发布后自动生效。

- **破坏性**：依赖升级到 GoAgent `v0.79.1`，`integration/postgres` 同步升级（contrib `durable/pgstore` 升到 `v0.13.0`）。含轮次但不含 `session/schema` 事件的旧会话日志在打开时被拒绝（`session.ErrSessionSchema`），不再续跑或重放，**升级前须跑完或放弃全部在途会话**。摘要与目标锚点按消息 `Kind` 识别，宿主自行构造时改用 `contextpolicy.SummaryMessage`、`contextpolicy.AnchorMessage`。`Kind` 不随 `llm.Message` 的 JSON 序列化，只随会话日志保存，宿主自行序列化历史再传回时摘要与锚点会变成普通用户消息；正文以摘要或锚点前缀开头的用户消息按普通用户原话处理。

- **破坏性**：新增 `taskspace` 组件与 `Host.Taskspace`，接入 GoAgent 的任务级工作区（`core/taskspace`），提供 `workspace_list`、`workspace_read`、`workspace_write` 与 `todo_write`。`todo_write` 从 `tools/coding` 移到该组件：删除 `coding.Workspace.Todos`、`coding.Todo`、`coding.ToolTodoWrite`，`coding.DefaultPolicy` 与 `base: coding` 不再放行 `todo_write`；宿主改用 `preset.Todos(ctx, space)`、`preset.Todo` 与 `preset.ToolTodoWrite`。待办清单写入工作区的 `plan/todos` 并落盘，重启后仍在；没有装配 `taskspace` 组件时不再有 `todo_write`。运行前须用 `taskspace.WithTask` 绑定任务，否则工作区工具全部被拒绝。
  - `compaction` 附注改为任务工作区概况：当前待办、获批计划的开头与最近 30 个条目的索引；停滞提示不再建议更新待办，有 `taskspace` 组件且运行绑定了任务时改为提示用 `workspace_write` 记 note。组件版本升到 4，**升级前须跑完或放弃全部在途持久运行**。
  - 子 Agent 与规划成员在任务工作区中写在父级前缀下的 `agents/<名>/<实例>/`，读范围同父级；后台子 Agent 的视图随子工作记录持久化（`background.Task` 新增 `SpaceTask`、`SpaceRead`、`SpaceWrite`）。子 Agent 完成后结果附带它写下的条目引用（`refs`，后台在状态查询中返回）。升级前已启动的后台子工作恢复后不绑定任务。`planning-members` 组件 id 含 `/` 时 Build 失败。
  - **破坏性**：后台子 Agent 缺 `CallID` 时调用被拒绝。此前子工作 ID 取运行级执行键，同一运行里的第二次启动会撞上第一次的记录。
  - `plan-mode` 组件版本升到 2，**升级前须跑完或放弃全部在途持久运行**：`exit_plan_mode` 获批后由宿主把计划写入 `plan/approved`（模型不能写）；计划超过 64 KiB 时在审批前作为参数错误退回模型；持久运行中断后按写入键核对，不重复写。计划模式默认放行的工具加入 `workspace_list`、`workspace_read`、`workspace_write`。
- **破坏性**：`compaction` 组件改为装配 GoAgent 的 `contextpolicy.Compaction`，`Assembly` 新增 `Compaction` 字段，`Configure` 把它写入 `Spec.Compaction`（宿主已设置时被覆盖），由 builder 挂压缩钩子。harness 自己的压缩实现删除。YAML 配置不变，行为变化如下：
  - 超出上下文后的恢复压缩只在非持久运行、且尚未向调用方输出内容时进行，其余情形直接返回原错误。持久运行只靠每步请求前的压缩，`maxTokens` 须比模型上下文窗口留足余量。
  - 摘要失败的说明只写错误类别，不再带供应方原文；可重试的错误多请求一次摘要；任何预算停止都中止运行，不再退化为省略说明。失败说明会列出被压缩部分的工具错误（最多 20 条，每条截到 200 字符）。
  - 目标锚点（`contextpolicy.AnchorMessage`）不再被压掉。
  - 摘要格式：待办与停滞提示改放在 `[附注]` 标记之后，依赖摘要原文格式的外部解析需调整。
  - 压缩钩子由 `<作用域>/compact/pre-step` 改为 builder 内置的 `compaction`，排在所有 PreStep 钩子之后；恢复钩子排在 `RetryTransient` 之后，超长错误（含 413）不被它重试。prompt-submit、计划模式恢复与 loop-detect 看到的是未压缩的对话。
  - 估算计入图片，带图的对话会更早触发压缩。
  - 摘要提示词改用 GoAgent 的默认提示词，harness 的补充要求接在其后。
  - 计划的保留形式：不再生成 `[已获批的计划]` 用户消息，改为保留被压缩部分里最近一次成功的计划模式切换（`enter_plan_mode` 或获批的 `exit_plan_mode`）的调用与结果；切换所在的 assistant 消息还有其他调用或过长时，只保留这次调用与推理，正文与提供方状态丢弃，计划与推理过长时截断，占用的预算从用户原话中扣除。此前压缩吞掉 `exit_plan_mode` 的结果后，新进程会回到初始的计划模式。
  - 组件版本升到 3。**升级前须跑完或放弃全部在途持久运行**：PreStep 钩子列表变化导致恢复时报意图不符，装配清单摘要变化使 `PinManifest` 返回 `ErrManifestChanged`（父 Agent 的清单含子 Agent 摘要，同样受影响）。
- **行为变化**：后台子 Agent 的状态查询工具（`agent_<id>_status`）声明 `ReadOnly`。运行被其他工具的不可信输出污点后，调用它不再需要审批；权限规则照常生效。宿主不要把 `tools/middleware` 的结果缓存套在它上面，否则会一直返回第一次查到的状态。
- **破坏性**：依赖升级到 GoAgent `v0.75.0`。`coding.NewWorkspace` 的默认本地执行器不再把宿主的全部环境变量交给命令，只继承 `PATH`、`LANG`、`LC_ALL`、`TZ`、`TMPDIR`；依赖 `HOME`（Go 构建缓存、`~/.gitconfig`）或 git 身份变量的命令，宿主须用 `coding.WithExecutor(env.LocalExecutor{Root: root, Env: ...})` 声明。经 `preset` 装配的工作区走 `sandbox.Executor`，仍只继承 `PATH`、`LANG`、`LC_ALL`、`TZ` 与 `envAllowlist`（不含 `TMPDIR`），不受影响。`integration/postgres` 同步升级。
- 修复：后台子 Agent 的状态查询工具（`agent_<id>_status`）的调用被取消、超时或进程崩溃打断后，durable 恢复时返回 `durable.ErrOperationAttention`。查询没有副作用，现在恢复后重新查询，连续三次被打断才停下。
- **行为变化**（随 GoAgent `v0.74.0`）：既未声明 `ReadOnly`、也没有自带 `DurableOperationPolicy` 的工具，调用已开始但未完成时，durable 崩溃恢复后不再自动重跑，返回 `durable.ErrOperationAttention` 等待核对；已完成的调用仍从日志回放。`read_file`、`glob`、`grep` 声明了 `ReadOnly`，恢复后照常重跑；运行被其他工具的不可信输出污点后，调用这三个工具也不需要审批。宿主不要把 `tools/middleware` 的结果缓存套在编码工具上：它会缓存这三个工具的结果，`read_file` 命中缓存时不更新已读版本，文件被改动后 `edit_file` 会一直以“读后被改”被拒，重读也无法解除。`todo_write`、计划模式与 git 工具不是只读，保持原样。
- **破坏性**：依赖升级到 GoAgent `v0.68.0`。`preset.Configure` 改为 `Configure(builder.Spec, *Assembly) builder.Spec`，由宿主调用 `builder.Build(ctx, spec)`；`preset.Loop` 的字段改为 `builder.HookRule` 切片。`Assembler.AddPreStep`、`AddRequest`、`AddRequestError`、`AddTurnStopping`、`AddPreHook`、`AddPostHook` 签名不变，钩子名按 preset、组件与登记顺序生成（如 `coder/plan/pre-step#1`），会话授权依此名持久化；策略钩子名为 `<scope>/policy`，宿主追加的钩子不得与这些名字重名。钩子名进入持久意图，升级前开始的 durable 运行无法在新版本上续跑。新增常量 `RetryTransientHook`。
- **破坏性**：GoAgent 把审批答复记在运行日志中，后台子 Agent 已批准的调用在重启后回放答复、附着到仍在运行的命令，不再重新审批；不再有重启后被拒即终止命令的行为。
- 工具超时与持久意图版本改由 `Descriptor()` 声明，`permissions`、`planning-members`、`subagent` 与编码命令工具的包装转发被包装工具的元数据。
- 修复 `planning-members`：GoAgent 的 Pipeline 在建 Dispatcher 时固定调用前钩子，规划成员改为在建 Dispatcher 前拒绝工具替代；此前在装配后改写钩子，升级后不再生效。孙级 Agent 继承的父钩子同样拒绝替代。
- `integration/postgres` 测试改用 `durable.ErrLeaseLost`，依赖固定到适配 `v0.68.0` 的 contrib `durable/pgstore` 伪版本 `v0.9.1-0.20261211072804-878aac872bcf`。

- 新增实验性 `planning`：结构化目标与澄清、固定槽DAG执行、证据验收、有界重规划和持久恢复；默认单槽，资源与权限由宿主声明。
- 新增 `planning-members` 和受信成员装配，保留journal与根预算，继承父权限及沙箱限制；本轮拒绝嵌套subagent和显式工具替代，效果未知时转核对而非重写。
- 新增离线规划案例、预登记任务评估和记忆布局消融适配。离线通过只表示工程契约成立，不代表模型质量或成本收益。详见[规划指南](planning/README_CN.md)与[示例](examples/planning-agent/README_CN.md)。
- 依赖固定到远端核心伪版本 `v0.60.1-0.20261123132038-4ccdc96483d1`，同步Steer/Followup与Builder接口并包含新增记忆API，无需本地replace；该版本不是正式发布标签。
- 修复后台满容量进度、异构Worker确认，以及评估Ctrl-C终态、取消用量和重复会话ID校验；验收工具保存并核验真实退出状态。

- 修复 SSH 集成测试的 runner 构建目标：显式构建 Linux 静态二进制，避免 macOS/Windows 宿主生成的程序在 Linux 测试容器中报 `Exec format error`；增加不依赖 Docker 的 ELF 目标回归。
- 变更：`compaction` 的摘要请求改用 `llm.Chat(ctx, model, msgs)`，经模型的 `CompleteStream` 收集完整回答。需要 GoAgent 收敛后的 `llm.Client`（只有 `CompleteStream` 与 `Provider`）；只实现了 `Chat` 的摘要模型改为实现 `CompleteStream`。
- `loop-detect`（版本 2）：新增相近命令的提醒（`commandRepeats`，默认 6）。DeepSeek 实测中常反复运行同一测试、只换 `-count` 与输出过滤，或用 heredoc 反复重写同一个临时测试文件，每次结果都不同，原有的相同调用统计发现不了，直到用尽 100 次请求。
- `env-context`（版本 2）：在环境说明中写出命令的沙箱限制：只读或限写、不能联网、native 后端禁用 Unix 域套接字，并说明受限制必然失败的命令不必排查。原先模型会反复排查监听 unix socket 的测试为何失败。
- 修复 `eval/swebench`：运行时限恰好在模型请求途中到期时，结果被归为 `model_service`、不计入解决率的分母，续跑时还会重做。现在归为 `agent_stopped`。
- 修复 `eval/swebench`：官方镜像缺的依赖在评测时才下载，网络偶发超时会让测试包无法编译、目标测试记为 MISSING，被当成补丁没修对。现在识别模块下载失败，最多重试 2 次，仍失败则记为环境问题并在续跑时重做。新增 `-verify build|test` 选择 Agent 结束前的检查（默认 test），便于用同一程序对比；结果与 `summary.json` 记录所用的检查。
- 修复 `eval/swebench`：DeepSeek 每次请求的输出上限由 2000 提高到模型允许的 8192，较大的 `edit_file` 参数原先会被截断（finish=length），运行随之中止。
- `verify-before-stop`：改动过的文件按路径排序作为位置参数传给检查命令，命令可用 `"$@"` 只测试相关的包，不必在编译与全量测试之间二选一。验证失败的反馈提示模型：与本次改动无关的失败（如改动前就失败的测试）说明即可，不要修改无关代码。`coding.Workspace.RunCheck` 增加可选的位置参数。
- `eval/swebench`：每条结果带上分类（resolved、wrong_fix、regression、no_patch、apply_failed、agent_stopped、model_service、env）与所用模型；运行结束写出 `summary.json`（解决率、分类计数、平均耗时与请求数、每题结果），环境与模型服务失败不计入分母。`-baseline` 与之前的 `summary.json` 比较，有退步时退出码为 2；`-mode report` 只汇总已有结果；`-ids @文件` 从文件读取题号。Agent 结束前的检查由 `go build ./...` 改为编译后再测试改动过的包。按 `-model` 检查对应的 API Key，原先总是要求 `DEEPSEEK_API_KEY`。
- 新增 `eval/swebench`：在 SWE-bench Multilingual 的 Go 子集（42 题，caddy、gin、prometheus、hugo、terraform）上评测编码 Agent。Agent 在 native 沙箱中解题，Go 版本按官方镜像设置 `GOTOOLCHAIN`；补丁由官方镜像和官方评测脚本判定，先用官方补丁校验每题的评测环境。镜像在后台预拉，中断后重跑跳过已完成的部分（因模型服务出错而中止的 Agent 运行除外），每次模型请求的耗时写入 `requests.log`。模型请求最多重试 20 次，已输出部分内容再断流的请求也会重发。`-model` 选择 `deepseek`（deepseek-chat，默认）或 `minimax`（MiniMax-M3，经 OpenAI 兼容接口）；MiniMax 的思考计入输出 token，每次请求的输出上限设为 32000，Builder 默认的 2000 常在调用工具前就被耗尽。
- 变更：`workspace` 的 `executor` 缺省值由 `docker` 改为 `native`。本机沙箱每条命令只需毫秒级开销，Docker 后端每条命令都要创建容器。依赖旧缺省的配置需显式写 `executor: docker`；只写了 `image` 而没写 `executor` 的配置会报错并给出这条提示。native 后端不可用时 Build 失败，不回退。
- 修复：沙箱执行器每条命令前都完整探测一次后端，Docker 后端要为此创建多个容器，在机械硬盘上一条 `true` 也要 35 秒左右。现在按后端、镜像、隔离实现、沙箱模式、网络与 `PATH` 缓存探测通过的结果，同一配置只探测一次：Docker 降到约 3 秒，native 从约 38 毫秒降到 5 毫秒。`Probe` 仍完整探测并刷新缓存；探测失败不缓存。
- 新增 `wrap-up` 组件：本轮最后一次请求撤掉工具时，以及距运行截止不到 `warnBefore`（默认 1m）时，要求模型收尾并说明未完成的部分。原先两种情况模型都不知情。`preset.Loop` 增加 `Request`，组件经 `Assembler.AddRequest` 按步调整推理强度或换模型。需要 GoAgent 的 `PromptScope.Final`、`Deadline` 与 `ModelRequest.Final`。
- `compaction`（版本 2）：压缩时原样保留第一条与最近的用户消息（合计约 `keepTokens/2`）和最近获批的计划，工作区待办附在摘要后；旧摘要不再被截断，交给摘要模型时去掉其中附带的待办。对话记录放在分隔标记中并在其后重申要求，防止摘要模型续写对话、编造没有发生的调用。摘要篇幅限制在 `keepTokens/2` 字以内；连续两次以上的压缩之间没有修改文件或提交时，在摘要后提示模型分批读取、根据已有结论直接修改或换思路，避免读入即被压缩再读、反复调试的循环。摘要请求计入根预算。摘要失败时退化为省略说明，并原样带上被压缩部分里的旧摘要，不再中止运行，取消与预算耗尽除外。可压缩的部分只剩旧摘要和原样保留的消息时不再压缩。超出上下文后的强制压缩只保留最近一次交互，原先在默认 `keepTokens` 下往往只压缩了第一条用户消息。
- 修复：提权被拒时说明下一步怎么做。已在不低于所申请的模式下运行时先拒绝，并提示去掉 `sandbox_permissions` 与 `justification` 重试；没有稳定的会话与调用 ID 时同样提示，模型不再反复申请提权。
- 变更：`Configure` 默认开启 GoAgent 的 `WithToolErrorFeedback`，并在组件钩子之后追加 `RetryTransient(3)`。模型调错工具名、参数不是 JSON 或工具执行失败时交还模型纠正；429、5xx 与连接错误按退避重试。需要包含该选项的 GoAgent 版本。
- 修复：前台子 Agent 失败（如达到 MaxIterations、超时）作为业务拒绝交还父 Agent，不再中止父 Agent；父运行已结束、预算耗尽、等待审批与 panic 仍中止。
- 修复：单次提权审批超时按拒绝交给模型，不再中止运行；运行本身被取消时仍返回错误。
- 新增 `env-context` 组件：装配时在工作区执行器内探测系统、git 状态与工具链版本，连同根目录列表拼进系统提示词，模型不必先花几步探索环境。`coding.Workspace.Environment` 提供同样的快照。
- 新增 `loop-detect` 组件：相同参数与相同结果的工具调用重复，或同一文件反复编辑时提醒模型重新考虑做法，可选在重复过多时结束本轮。
- 新增 `verify-before-stop`：模型给出最终答复前在工作区运行检查命令，失败时把输出交还模型续跑，默认最多 3 次。本会话还没有经写入类工具改动文件时不检查。`coding.Workspace` 增加 `RunCheck`。
- `claude-code-hooks` 的 `Stop`：`stop_hook_active` 只在本轮已因 Stop 钩子续跑时为 true，用户 Steer 不再使它为 true。需要 GoAgent 的 `Stopping.Blocked`。
- 修复：SSH 实例销毁时如果按键命令刚启动、监管进程还没记下它的 pid，这条命令会漏掉并继续运行。现在先等 pid 写好（最多 3 秒）再结束监管进程。
- 修复：Docker 后端的命令超时或取消落在容器创建期间时会留下 `created` 状态的容器。现在先创建再启动，创建不随 ctx 取消（上限 1 分钟），镜像不在本地时先拉取。
- 修复：调用方的超时或取消在探测期间到期时，Docker 后端和固定 `Executor.Runner` 的 native 后端返回 `ErrUnavailable`，现在返回上下文错误，与自动选择后端时一致。
- 依赖升级到 GoAgent v0.41.0，其中包含 v0.38.1 对 `env.DockerExecutor` 容器泄漏的修复；v0.39.1 起运行超时报告为超时而不是 `unexpected EOF`，结束帧前的连接中断会重试。
- 新增 `effects`：持久的外部副作用队列，决定与待办原子提交，结果未知时不盲目重做。
- 新增 `background`：有稳定身份的子工作，重启后找回，完成后通知所有者，提供等待上限、交接和为人保留的槽位。
- `subagent` 组件增加 `mode: background`，由 `Host.Background` 持有子 Agent。默认仍是同步的前台模式。
- 后台子 Agent 需要审批时进入 `waiting`，宿主用 `Manager.Resume` 和 `ApprovalAllow`、`ApprovalDeny` 答复，不再调用 `Host.Approver`；提供 `<toolName>_status` 查询工具。
- 托管沙箱的责任跟随后台子工作：每个 child 有自己的实例，重启后连回，结束时才销毁；宿主借出或保留的实例不受影响。新增 `Registry.OpenWith`、`Registry.FindByScope`、`Registry.Destroy`、`Registry.Placeholder` 和可选的 `InstanceFinder`。
- 增加 `integration/postgres` 独立模块，CI 在真实 Postgres 上验证后台子工作；`integration` 增加基于 Docker 的测试 Provider，验证托管沙箱的生命周期。
- 后台子工作重启后恢复预算和会话身份，并固定装配清单，变化时记为失败（`manifest_changed`）。
- `BuilderRunner` 在后台链路中开启 `WithInterruptedModelResend`：停在模型请求中途的子工作重启后重发并继续，可能重复计费，每次计入预算。不可重跑的工具仍不重跑。
- `run_command` 在后端实现 `KeyedExecutor` 时，重启后附着到原命令并取回结果，不重跑；新增 `CommandSupervisor`，用沙箱内的 POSIX 工具实现这项能力。
- 新增 `sandboxtest`：Provider 契约测试和故障注入。Docker 和自托管 OpenSandbox 的测试 Provider 都已通过。
- `native` 后端在 Linux 上增加 Landlock：Bubblewrap 探测不通过时回退，新增 `Executor.Runner`、`Report.Runner`，恢复契约记录回退。内核低于 6.12 时上报 `partial`，低于 6.2 时不可用。
- 新增 `sandbox/sshsandbox` 和 `cmd/sandbox-runner`：把 Linux SSH 主机上的目录作为沙箱实例，命令由远端的本机隔离后端执行，支持断线后取回结果。
- 修复子工作被终止后资源释放可能延迟 5 秒：Runner 退出时不再写多余的结果。
- 修复托管沙箱泄漏和释放卡住：`Create` 响应丢失时保留分配意图并在释放时核对（新增 `ErrNotCreated`，Provider 确认没有实例时要返回它）；`Registry.Destroy` 可以删除已停止或已不存在的实例（新增 `InstanceDestroyer`、`ErrInstanceNotFound`）；实例在重启时已消失记为 `sandbox_gone`。
- 修复原生沙箱偶发 `ErrUnavailable`：`bwrap` 重挂宿主挂载点时与其他进程（如 Docker）的卸载竞争，现在重新启动；网络探测失败的错误信息带上退出码和输出。
- 修复技能说明与参考文件的符号链接越界读取，固定技能目录句柄并在关闭时释放。
- 修复文件分页整数溢出、整数参数范围校验和 10 MiB 单行搜索漏报；拒绝配置中的尾随 YAML 文档。
- 将边界审计用例纳入默认回归测试。
- 从 GoAgent 提取 Preset、编码工具、编码与计划模式示例及原有回归测试。
- 依赖 GoAgent v0.23.0 的公开接口，保留原有配置格式及行为。
- 增加公开 API 的持久图审批、工具执行与完成后恢复验证，以及临时 workspace 跨仓验证脚本。
- 源码发布到 `kart-io/goagent-harness` 的 `main` 分支，尚未发布版本标签；来源和导入迁移见 NOTICE 与 docs/MIGRATION.md。
