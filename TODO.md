# NocoBase v3 Go 后端迁移 TODO

最后更新于 2026-12-31。本仓库是独立的非官方开发版本，基于 [NocoBase v3 的 0057221f49](https://github.com/nocobase/nocobase/commit/0057221f49c03165be17aa9b69c6530e2f64589d)。保留上游前端、插件及 SDK，新增 [Go 服务](packages/app/go-server/)、反馈入口和工单实验。尚未完成生产替代验收。

**下次先做审批版本激活** `POST /approvalFlows/:key/versions/:versionNo/enable`，然后接管人员环境编辑 `PATCH /approvalFlows/:key/versions/:versionNo/env`。两条已有 Go 处理逻辑，尚未移交原版 TS 管理服务。

## 设计边界

- 仅推进社区版和 PostgreSQL。仓库保留其他方言的历史源码与测试夹具。不要运行默认回退 SQLite 的测试、全库测试或其他数据库实例。
- 生产由 Go 主进程独立运行。构建期用 esbuild 打包原版 TypeScript，运行期通过 `internal/script` 和 `internal/moe` 执行。Node.js 仅用于构建、原版参考服务和测试工具。
- 保留原版 Provider、路由、校验、业务语义及扩展生命周期。Go 宿主管理数据库、队列、锁、缓存、网络、文件、密钥。按插件和操作授权，禁止把真实凭据、私钥、Cookie、连接串交给 VM。
- 普通脚本上限 1 秒、16 MiB。慢 I/O 在 VM 外执行，只在原请求所属的同一代 VM 续跑。取消要清理，超限销毁实例，禁止重放已有副作用。
- 原版清单见 [v3-reference-v1.json](packages/app/go-server/internal/inventory/testdata/v3-reference-v1.json)。下文 `internal/` 和 `cmd/` 路径均相对 `packages/app/go-server/`。

## 已验证到哪里

- [x] Go 应用启动、安装、会话、重启、PostgreSQL 数据内核，默认 112 条迁移。历史上验证过 beta.1 至 beta.15 升级及双向备份恢复，需在最终版本重验。
- [x] 30 个正式插件中 29 个已切到 TS 入口。`internal/serverplugins/catalog.go` 中 Agents 仍用原生入口。多个已接入插件仍由 Go 承接部分业务和后台任务。入口数不能用于判断功能等价。
- [x] 审批已接管 21/44 条路由。最近完成版本和流程删除，验证了 201 条草稿与附件元数据在末尾外键故障时整批回滚、解锁后成功删除。
- [x] 调度读请求支持受控分批续跑。验证了 PostgreSQL 锁等待下短请求返回 504、等待 1.25 秒后正常读回、后续写入及重启。保留 3 秒后端探针和普通脚本预算。此前一次 500 的具体慢操作未单独确认。
- [x] 最近一批 16 项顶层测试通过。包含 2 项调度查询、1 项调度应用、7 项 Hono/协议/脚本测试，以及扩展包的审批、调度、部署配置、权限集、受限 API Key、安装会话与重启测试。
- [x] 较早的五种部署组合中 681 项读取状态一致，641 项严格同体，40 项需按语义比较，31 组写入及配置验证通过。曾验证真实 React 页面和 Linux ARM64 无 Node 部署。以上早于部分插件切换，不能代替最终验收。

## P0 · 审批及最后一个正式插件

- [ ] **版本激活**。对照 `packages/plugins/app-plugin-approvals/server/routes/management/enable-version.ts`、`definitions/management/versions.ts`、`definitions/service.ts`。沿用 `internal/tsroutes/approvals_module.go`、`approvals_write.go`、`routes.go` 和 `internal/approvals/settings_write.go` 的授权、响应核验与事务模式。接管后禁止生产走旧路由。
  - [ ] 校验个人身份、manage + view、原版 Zod、审计目标、revision、缺失人员、`reviewedTest`。默认未测试键为 `/notRun/0/0/false`。`enableFlow=false` 保持已有启用状态。
  - [ ] 锁住流程与目标版本，按 revision 条件更新。仅对 import/package 且 hash 非空的交付更新 applied、hash、envHash 和 sections。对照 `definitions/deliveries.ts` 区分规范化环境哈希与保序的分区 JSON。提交成功后再发 activated。
  - [ ] 在 `internal/parity/approval_mutation_test.go` 覆盖未登录、权限不足、受限 Key、过期审阅、并发冲突、数据库故障回滚、成功后版本详情一致。禁止将原始文件和完整环境送进管理 VM。
- [ ] **版本人员编辑**。对照 `definitions/management/editor.ts` 的 `applyEnvPatch`、`saveVersion`、`editorView`。核验未知用户与节点、去重及顺序、清空、scope、已使用版本冻结优先于修订冲突、启用中的当前版本额外授权、无变化时的修订号与事件路径。
- [ ] 以 `packages/plugins/app-plugin-approvals/server/routes/index.ts` 为准，逐条迁移其余任务动作、申请与重提、撤回、评论、附件、详情、关系选项、路径预览和自定义动作。每条做原版与 Go 的权限、返回、持久化和失败对照。
- [ ] 补齐 ApprovalFlowsProvider 的配置、导入、UI 包校验、工作流引擎、jobs 和 HookOutbox。补 direct-only 发起人隔离、部门及复合范围、跨版本草稿关系字段、附件物理文件提交与回滚、静态 hook 权限分析。
- [ ] **Agents**。最后一个正式入口。对照 `packages/plugins/app-plugin-agents/server/`，接入真实注册、Hono、权限、生命周期和后台服务。复用 `internal/agents/` 已有聊天、模型、工具、上下文、确认和任务能力。验收真实 TS 贡献者、Runner 与在线协议。

## P1 · 完整业务、SDK 与交付

- [ ] Authentication / Authorization 补动态认证器、配置订阅与重建、扩展网关、复合授权、Inspector、最后管理员竞争和凭据隔离。
- [ ] Mail / Notification / Knowledge 补 IMAP IDLE、队列续租及异常恢复、第三方 Provider、索引后台任务、在线检索工具及多实例测试。
- [ ] 逐插件核对原服务、后台任务、配置更新、审计、重启和卸载。重点回看 Scheduler 分布式任务、File 动态策略、Template Print 复杂 DOCX、Config 同步和第三方扩展。Carbone 动态代码路径目前由受控 XML 解释器承接。
- [ ] 逐一验收 17 个公开示例插件、SDK 扩展、CLI、Host、Runner、Installer、备份恢复与断点升级。保留默认 Department 与可选 Organization 互斥关系。
- [ ] 继续 `dev/feedback-loop/`、`dev/db/examples/repair-desk/`、`scripts/eval-tickets.mjs` 和模板中的可选反馈入口。完成客户反馈转工单、研发 Agent、独立验收、授权发布和回滚。相关旧示例含 SQLite，先准备独立 PG 测试路径。

## P2 · 最终验收

- [ ] 重建 stock、examples、extended、organization、sdk 五套原版和 Go 包。重跑完整读写差分，逐条说明差异，检查权限、数据、副作用及重启，不以路径数量作为验收标准。
- [ ] 重建各历史版本的独立 PostgreSQL 夹具，验证逐版升级、失败续跑、恢复、回滚、自定义 schema 和数据保留。重新核对原版约束回滚、空 down、Explorer 首读副作用、WebSocket 退出码及缓存头差异。
- [ ] 用原版 React 实测登录、业务增改、审批、消息及实时重连。检查 Linux ARM64 非 root、根只读、无 Node 进程、TLS、备份篡改拒绝与恢复。

## 恢复验证

在仓库根目录按上游锁文件安装依赖。上次环境为 Node 24.15、Go 1.27.3、PostgreSQL 16.16、Redis 7.2.3。独立数据库、Redis、构建包和日志不随仓库分发。请在空白隔离环境中重建，勿继承生产配置或复用业务库。

以下命令从仓库根目录开始。先设置 `PG_SOCKET` 为独占的 PostgreSQL Unix socket 目录，端口 5432，测试用户 `nbparity` 具备建库权限。`REDIS_SOCKET` 指向独立 Redis socket。只在隔离环境运行。

```bash
cd packages/app/go-server
: "${PG_SOCKET:?Set PG_SOCKET}" "${REDIS_SOCKET:?Set REDIS_SOCKET}"
test -S "$PG_SOCKET/.s.PGSQL.5432" && test -S "$REDIS_SOCKET" || exit 1
work=$(mktemp -d)
pg_test() {
  env -i PATH="$PATH" HOME="$HOME" TMPDIR="$work" GOCACHE="$work/go-cache" \
    GOFLAGS=-p=2 GOMAXPROCS=2 NB_DATABASE_TEST_PG_HOST="$PG_SOCKET" \
    NB_DATABASE_TEST_PG_USERNAME=nbparity NOCOBASE_TEST_CACHE_REDIS_SOCKET="$REDIS_SOCKET" \
    STOCKPG_TEST_ADMIN_DSN="host=$PG_SOCKET user=nbparity dbname=postgres sslmode=disable" \
    NOCOBASE_TS_DATABASE_POSTGRES_DSN="host=$PG_SOCKET user=nbparity dbname=postgres sslmode=disable" \
    "$@"
}
pg_test go test -p 1 -count=1 -v -run '^TestScheduler(IsolationPostgres|QueriesAndRollbackPostgres)$' ./internal/tsquery
pg_test go test -p 1 -count=1 -v -run '^TestPostgresSchedulerPlugin$' ./internal/application
```

审批差分使用 `pg_test node cmd/build-reference/build.mjs --postgres --profile default` 构建 extended 参考。从生成的 `reference.json` 取 `workspace`、`openapi` 和 `dist`。用 `pg_test go run ./cmd/package-default -assets-only -workspace "$workspace" -openapi "$openapi" -out "$go_dist"` 生成新的 Go 包，目标用新的绝对路径。

```bash
pg_test NB_EXTENSION_PG_REFERENCE_DIST="${dist:?}" NB_EXTENSION_PG_DIST="${go_dist:?}" \
  go test -p 1 -count=1 -timeout=300s -v -run '^TestPostgresApprovalMutationParity$' ./internal/parity
```

确认 standard 和 hooks 均实际 PASS，跳过不算通过。审批独立包测试另需 `--profile stock` 生成的默认库，克隆为 `nocobase_reference` 后仅对临时副本写入。涉及模型、邮件、短信、存储及 Runner 的测试只使用本机专用夹具。向量验证须独占回环端口 11434，禁止连接已有服务。

## 许可和发布

本仓库公开的是基于 NocoBase v3 社区版的非官方实验性移植源码，包括 Go 后端、反馈入口和工单示例。商业版与 Studio 私有代码不在本项目范围内。

保留 [NocoBase 许可协议](LICENSE.txt)、[Apache 2.0](LICENSE-APACHE.txt)、原始版权及界面品牌和链接。第 4.2 条规定补充条款优先。按第 5.2 至 5.5 条，须保留规定的品牌展示和知识产权声明，不得向公众提供 AI 应用开发平台或 Agent 开发平台 SaaS/PaaS，也不得公开发布与商业版功能相同或实质相似的扩展。发布新扩展前须对照官方商业版功能清单复核。
