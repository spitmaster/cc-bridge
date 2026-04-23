# 架构与模块设计

## 一、整体架构

```
┌─────────────────────────────────────────────────────────────┐
│                    cc-bridge.exe (单进程)                    │
│                                                             │
│  ┌────────────────────────────────────────────────────────┐ │
│  │            HTTP Server (net/http, 单端口复用)          │ │
│  │                                                        │ │
│  │  /webhook/feishu   →  FeishuBot                        │ │
│  │  /api/*            →  WebAPI (REST)                    │ │
│  │  /events           →  SSE (日志 + 状态流)              │ │
│  │  /*                →  Static (embed 前端资源)          │ │
│  └────────────────────────────────────────────────────────┘ │
│          │             │              │             │       │
│          ▼             ▼              ▼             ▼       │
│  ┌──────────┐  ┌────────────┐  ┌────────────┐ ┌──────────┐  │
│  │FeishuBot │  │  Router    │  │ WebAPI     │ │ EventBus │  │
│  │ 验签/格式 │ │指令解析路由 │  │配置CRUD    │ │ 广播事件 │  │
│  └────┬─────┘  └─────┬──────┘  └─────┬──────┘ └────┬─────┘  │
│       │              │               │             │       │
│       └──────────────┴───────────────┼─────────────┘       │
│                                      ▼                     │
│                         ┌─────────────────────┐            │
│                         │   ClaudeManager     │            │
│                         │  进程池 / 保活 / IO  │            │
│                         │ map[string]*Process │            │
│                         └──────────┬──────────┘            │
│                                    │                       │
│                    ┌───────────────┼───────────────┐       │
│                    ▼               ▼               ▼       │
│              ┌──────────┐   ┌──────────┐   ┌──────────┐    │
│              │ claude   │   │ claude   │   │ claude   │    │
│              │ (proj-a) │   │ (proj-b) │   │ (proj-c) │    │
│              └──────────┘   └──────────┘   └──────────┘    │
│                                                            │
│  ┌────────────────────────────────────────────────────────┐│
│  │   Config(viper, 读写+热加载) │ Logger(zap, 分级切割) ││
│  └────────────────────────────────────────────────────────┘│
└─────────────────────────────────────────────────────────────┘
                         │
                         ▼
                本地 Browser (127.0.0.1)
```

## 二、模块职责

### 2.1 Config(配置模块)

- **读**:viper 加载 `config.yaml`,首次启动若不存在则写入模板并弹出 UI 引导
- **写**:Web UI 保存时落盘,保持 YAML 注释格式(用 `yaml.v3` 或手写模板,避免 viper 写回丢注释)
- **热加载**:监听 `config.yaml` 变更(fsnotify),或 Web API 写入后主动触发 `Reload()`
- **加密**:Secret 字段序列化前用 AES-GCM 加密,key 来自机器指纹(MachineGUID)。解密失败则视为明文兼容旧版
- **校验**:启动 / 保存时校验项目路径存在、端口空闲、Webhook URL 合法

### 2.2 HTTP Server

单个 `net/http` Server,路由分流:

| 前缀 | 处理器 | 说明 |
|------|--------|------|
| `/webhook/feishu` | FeishuBot | 飞书回调,验签后进 Router |
| `/api/*` | WebAPI | 配置/项目/进程的 REST 操作 |
| `/events` | EventBus | SSE,日志与状态事件流 |
| `/` 及其他 | StaticFS | `//go:embed web/dist` 的前端资源 |

- 默认绑定 `127.0.0.1:<port>`,用户改为 `0.0.0.0` 时强制要求设置访问口令(Basic Auth 或 Session)
- 启动完成后调用 `browser.OpenURL("http://127.0.0.1:<port>")`

### 2.3 FeishuBot(飞书交互)

- **入向**:验签(Encrypt Key / Verification Token)→ 解密(如开启加密)→ 解析消息体 → 交给 Router
- **出向**:调 `im/v1/messages` 发送回复;超 30KB 内容分段或转附件
- **失败重试**:3 次指数退避;失败后落日志 + EventBus 广播
- **Token 管理**:tenant_access_token 带 2 小时 TTL 的内存缓存 + 过期自动刷新

### 2.4 Router(指令解析与路由)

- 消息格式约定:`#<项目名> <指令正文>`,兼容 `@机器人` 前缀(飞书会把 @ 解析为 mention 结构)
- 校验:关键词白/黑名单、项目名是否存在、是否启用
- 路由:拿到项目名 → `ClaudeManager.Send(project, content)` → 返回一个"响应通道"(chan string)
- 流式:收到的每段 stdout 通过通道推给 FeishuBot,FeishuBot 决定合并/拆分

### 2.5 ClaudeManager(子进程池)

核心数据结构:

```go
type Process struct {
    Project   string
    Cmd       *exec.Cmd
    Stdin     io.WriteCloser
    Stdout    io.ReadCloser
    Stderr    io.ReadCloser
    State     atomic.Value // Running/Crashed/Restarting/Stopped
    StartedAt time.Time
    Restarts  int
    OutputBus *EventBus // 每进程独立 bus,供 SSE 订阅
}

type Manager struct {
    mu       sync.RWMutex
    pool     map[string]*Process
    cfg      *Config
    eventBus *EventBus
}
```

职责:

- `Start(project)` / `Stop(project)` / `Restart(project)` / `Send(project, msg)`
- 启动时 `cmd.StdinPipe/StdoutPipe/StderrPipe` + 各一个 goroutine 读取并推到 OutputBus
- 保活:每个 Process 一个守护 goroutine,`cmd.Wait()` 返回后根据退出码决定重启 or 熔断
- 重启退避:`min(30s, 2^restarts)`,重启计数每 10 分钟无异常清零
- 优雅退出:服务关闭时对每个子进程 stdin 写 `/quit`(如 Claude 支持)→ 等待 5s → SIGTERM → 再 5s → Kill

**关于 Claude Code CLI 的 stdin 交互模式**(关键风险):

- Claude Code 默认是 TTY 交互式,直接 pipe stdin/stdout 在 Windows 上可能无法正确换行触发
- 推荐使用 `claude -p "<prompt>"` 一次性模式 + `--output-format stream-json`,每次指令拉起短命子进程;
  上下文通过 `--resume <session-id>` 或 `--continue` 保持
- **等价于**:"进程池"退化为"每项目一份 session-id + 每次指令一个短命子进程"
- 这个选择需要在实现阶段实测确认,PRD 先保留两种方案,MVP 先实现短命子进程方案(更稳)

### 2.6 EventBus(事件总线)

- 内存发布订阅,订阅方为 SSE handler 与 UI 广播
- 事件类型:
  - `log` —— 日志行(按项目 tag)
  - `process_state` —— 进程状态变化
  - `feishu_message_in` / `feishu_message_out` —— 飞书消息日志
  - `config_reloaded` —— 配置变更通知
- 每订阅一个 chan,容量 256,满则丢弃最老(避免慢客户端拖垮服务)

### 2.7 Logger

- zap 生产配置,JSON 输出到文件 + 彩色输出到 stdout(exe 控制台窗口)
- lumberjack 做轮转:按大小 50MB + 保留 14 天
- **同时把每条日志发给 EventBus**,Web UI 实时查看

### 2.8 WebAPI

纯 HTTP/JSON,不走鉴权(localhost)或 Basic Auth(非 localhost)。详细端点见 [api.md](api.md)。

## 三、并发模型

- 主 goroutine:HTTP Server
- 每个子进程 3 个协程(stdin 写、stdout 读、stderr 读)+ 1 个守护
- EventBus 每订阅 1 个协程
- 总协程数量级:10 + 4 × projects + subscribers,对 Go 而言完全不是问题

并发原语:

- `sync.RWMutex` 保护 pool map
- 状态字段用 `atomic.Value` 或 `atomic.Int32` 避免读写冲突
- 子进程 IO 不共享 buffer,各自独立

## 四、前端技术选型

**MVP 选型**:HTMX + Alpine.js + Tailwind(Play CDN)+ Go `html/template`

- 优点:无 node 构建;所有静态资源 `//go:embed` 进 exe;代码量小
- 缺点:复杂交互(比如日志大列表虚拟滚动)表达力有限

**备选**:React/Vue + Vite,产物 `dist/` 目录再 embed。如后续 UI 复杂度上升再切换,接口层(REST/SSE)无需改动。

## 五、目录结构(规划)

```
cc-bridge/
├── cmd/cc-bridge/main.go         # 入口:加载配置、启动 HTTP、拉子进程、开浏览器
├── internal/
│   ├── config/                   # 读写、加密、热加载
│   ├── feishu/                   # Webhook 验签、消息发送
│   ├── router/                   # 指令解析与路由
│   ├── claude/                   # ClaudeManager 与 Process
│   ├── web/                      # WebAPI handlers
│   ├── events/                   # EventBus + SSE
│   └── logger/                   # zap 封装
├── web/                          # 前端源码(HTMX/Alpine 或 Vite 产物)
│   └── dist/                     # embed 目标
├── design/                       # 本设计文档目录
├── go.mod
└── README.md
```

## 六、关键风险与缓解

| 风险 | 可能后果 | 缓解 |
|------|----------|------|
| Claude CLI TTY 交互不兼容 pipe | 指令无法送达 / 输出截断 | 采用 `-p + --resume` 短命子进程方案 |
| Windows 子进程 SIGTERM 语义不同 | 退出不优雅 | 用 `taskkill` 或发送 Ctrl+Break(JobObject) |
| 飞书消息长度限制 | 长输出被截断 | 分段发送;超大内容转为文件附件上传 |
| 配置中 Secret 明文 | 文件泄露即凭据泄露 | AES-GCM 加密 + 机器指纹派生 key |
| Web UI 误开到公网 | 凭据被窃 | 默认仅 `127.0.0.1`;改为 `0.0.0.0` 强制口令 + 红色警告条 |
| 子进程反复崩溃 | CPU 飙高 | 指数退避 + 熔断;UI 可视告警 |
