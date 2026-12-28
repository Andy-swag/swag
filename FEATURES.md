# Swag Feature Map

Executable map of Swag's core capabilities, boundaries, and verification commands.

| Feature | Backend Boundary | Frontend Entry | Automated / Runtime Check |
| --- | --- | --- | --- |
| **Multi-Machine Fleet & Tunnel** | `internal/swag/hub.go`, `node.go`, `fleet.go` | `web/app.js` (`#v-devices`) | `go test -race ./...` · `swag list` |
| **Machine Dispatch Pool & Groups** | `store.go` (`MachinePolicy`, `PolicyFor`), `super.go` (`SpawnWithOptions`) | `web/app.js` (`#mach-policies`) | `TestMachinePolicyDefaults` |
| **Role & Auth Profiles (AK)** | `store.go` (`RoleProfile`), `profiles.go` (`~/.swag/profiles.json`) | `web/app.js` (`#settings-form`) | `TestBuildEnvExportCmd` · `TestArchSingleAgentStartPath` |
| **Unified Agent Launch & Pre-Trust** | `server.go` (`startAgentWithProfile`), `trust.go` (`trustAgyFolder`, `trustClaudeBypass`) | `web/app.js` (`#t-model`, `#d-head`) | `TestArchSingleAgentStartPath` · `trust_test.go` |
| **Timers (Machine / Group / Role)** | `store.go` (`Timer`), `super.go` (`tick`), `superapi.go` (`superAddTimer`) | `web/app.js` (`#timer-form`) | `swag timer ls` |
| **Main chat and pending decisions** | `conversation.go`, `conversation_api.go`, `msg_lifecycle.go` | `web/workspace.js`, `web/chat_engine.js` | `TestConversation`, `TestPending` |
| **Scoped outbound approval and fixed replies** | `approvals.go`, `peer_approval.go`, `approval_preview.go` | `web/peers.js`, `web/panels.js`, `web/approval-preview.js` | `TestApproval`, `TestPeerScopeApprovalAndPairingIsolation` |
| **Router and worker recovery** | `router_lifecycle.go`, `worker_launch.go` | `web/workspace.js` | `TestRouterRecovery`, `TestWorkerLaunch`, `TestReusedWorkerName` |
| **Worker delivery receipts** | `worker_delivery.go`, `worker_receipt.go` | `web/activity.js` | `TestWorkerDelivery` |
| **Short reconnects and actionable alerts** | `activity_stream.go`, `superapi.go` | `web/attention.js`, `web/activity.js`, `web/session-list.js` | `TestActivityResume`, `node --test scripts/attention.test.cjs` |
| **Shared dependencies across tasks and todos** | `todos.go`, `todo_blockers.go` | `web/todo-groups.js`, `web/panels.js` | `TestTodosSharedBlockersAcrossTasks`, `TestTodoBlockersRequireAnOpenDependency` |
| **Inbound Lark messages** | `lark_inbox.go`, `lark_consumer.go`, `lark_im_bridge.go`, `lark_callback.go` | `web/app.js` | `TestLarkConsumer`, `TestLarkDMInbox`, `TestLarkInbound`, `TestLarkDirectReply` |
| **Offline edits and conflict resolution** | `memory_sync.go`, `memory_conflict.go` | `web/workspace.js` | `TestMemoryOfflineRecoveryAndConcurrentEdit` |
| **Remote Dream & Memory Mirror** | `dream.go`, `dream_sync.go`, `sync.go` | `web/app.js` (`data-act="sync-mirror"`, `#x-dream-pin`) | `TestDirMirrorSyncAndPrune` · `ls ~/.swag/memory-mirror/` |
| **Feishu/Lark Notifications (Proxy)** | `lark.go`, `sync.go` (`larkNotify`, `larkStatus`) | `web/app.js` (`data-act="lark-test"`) | `TestArchSingleLarkSendPath` · `lark_test.go` |
| **External Sessions (`tmux`/Desktop)** | `external.go` (`locateExternal`), `desktop.go` | `web/app.js` (`#v-ext`) | `TestLocateExternalCodexResumeSameCwd` |
| **Token & Usage Dashboard** | `usage.go` (`scanLocalUsage`, `superUsage`, `nodeUsage`) | `web/panels.js` (`renderUsage`) | `TestScanCodexAndClaudeUsage` · `GET /api/super/usage` |
| **Native Quota & Multi-Provider Pool** | `quota.go` (`superQuota`, `nodeQuota`), `pool.go` (`poolResponses`, `superPoolProbe`) | `web/panels.js` (`renderPool`) | `TestParseCodexLatestQuota` · `TestPoolFailoverAndCooldown` |
| **Recent Session Archive** | `usage.go` (`superArchive`), `store.go` (`ArchivedSessions`) | `web/app.js` (`#x-archive`, `.side-arch`) | `POST /api/super/archive` |
| **Codebase Architecture Guardrails** | `internal/swag/arch_test.go` | `scripts/verify.sh` | `./scripts/verify.sh --live` |
| **Pre-publication privacy checks** | `scripts/check-sensitive.cjs` | `.githooks/`, `scripts/install-hooks.sh` | `node --test scripts/check-sensitive.test.cjs` |
