# REST / SSE API 规范

所有接口默认监听 `http://127.0.0.1:<port>`,请求与响应均为 JSON(`application/json`)。
非 `127.0.0.1` 绑定时需带 `Authorization: Basic <base64>` 头。

---

## 一、健康检查

### `GET /api/health`

```json
{
  "status": "ok",
  "version": "v0.1.0",
  "uptime_seconds": 12345,
  "process_count": 3
}
```

---

## 二、配置管理

### `GET /api/config`

返回全部配置(Secret 字段返回掩码,如 `"app_secret": "sk-****"`;真实值需调 `GET /api/config/reveal`)。

### `GET /api/config/reveal?field=feishu.app_secret`

返回指定敏感字段明文,用于 UI "显示"按钮。

### `PUT /api/config`

请求体为完整配置对象。成功后:

- 写回 `config.yaml`
- 触发热加载;变更涉及监听端口等字段时返回 `{"requires_restart": true}`

```json
// 响应
{ "ok": true, "requires_restart": false }
```

### `POST /api/config/test-feishu`

用当前表单中的飞书凭据做一次 `tenant_access_token` 获取测试,不落盘。

```json
// 请求
{ "app_id": "cli_xxx", "app_secret": "xxx" }
// 响应
{ "ok": true, "tenant_access_token_expires_in": 7200 }
// 或
{ "ok": false, "error": "invalid app_secret" }
```

---

## 三、项目管理

### `GET /api/projects`

```json
[
  {
    "name": "proj-a",
    "path": "D:/code/proj-a",
    "claude_args": ["--model", "sonnet"],
    "timeout_seconds": 300,
    "enabled": true,
    "state": "running",
    "pid": 12345,
    "started_at": "2026-04-23T02:00:00Z",
    "restarts": 0
  }
]
```

### `POST /api/projects` / `PUT /api/projects/:name` / `DELETE /api/projects/:name`

项目的增改删。保存后自动对应:

- 新增 + `enabled=true` → 启动子进程
- 修改 path/args → 重启子进程
- `enabled` 变 false → 停止子进程
- 删除 → 停止并从池中移除

---

## 四、进程控制

### `POST /api/projects/:name/start`
### `POST /api/projects/:name/stop`
### `POST /api/projects/:name/restart`

无请求体。响应:

```json
{ "ok": true, "state": "running" }
```

### `POST /api/projects/:name/send`

调试用,直接向 Claude 子进程发送消息,绕过飞书。

```json
// 请求
{ "content": "给 main.go 加一个日志打印" }
// 响应(立即返回,实际输出走 SSE)
{ "ok": true, "request_id": "req-abc123" }
```

UI 订阅 `/events?topic=process_output&project=proj-a&request_id=req-abc123` 获取流式回复。

---

## 五、日志

### `GET /api/logs?project=proj-a&level=INFO&limit=200&before=<ts>`

分页查历史日志(从落盘文件读)。实时流请用 SSE。

---

## 六、SSE 事件流

### `GET /events?topics=log,process_state,feishu_message`

`text/event-stream`,每条事件形如:

```
event: log
data: {"ts":"2026-04-23T02:10:00Z","level":"INFO","project":"proj-a","msg":"started"}

event: process_state
data: {"project":"proj-a","state":"running","pid":12345}

event: feishu_message_in
data: {"ts":"...","sender":"ou_xxx","project":"proj-a","content":"..."}

event: process_output
data: {"project":"proj-a","request_id":"req-abc123","chunk":"...","done":false}
```

客户端用 `EventSource` 订阅即可。支持 `?project=<name>` 过滤。

---

## 七、状态码约定

| 码 | 场景 |
|----|------|
| 200 | 成功 |
| 400 | 请求参数错误(字段缺失、格式非法) |
| 401 | 非 localhost 绑定时未带 Basic Auth |
| 404 | 项目不存在 |
| 409 | 状态冲突(如对已停止的进程再 stop) |
| 500 | 服务端错误 |

错误体统一格式:

```json
{ "error": "project not found", "code": "PROJECT_NOT_FOUND" }
```
