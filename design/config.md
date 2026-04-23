# 配置文件规范(`config.yaml`)

配置文件默认位于 exe 同目录。首次启动若不存在,服务会写入一份带注释的模板并引导用户在 Web UI 中填写。

## 一、完整示例

```yaml
# cc-bridge 配置文件

server:
  # Web UI + Webhook 监听地址。默认仅本机;改为 0.0.0.0 将强制启用口令
  bind: "127.0.0.1"
  port: 7788
  # 非 localhost 绑定时必填。明文存储会自动升级为 bcrypt
  auth_password: ""
  # 启动后是否自动打开浏览器
  auto_open_browser: true

feishu:
  app_id: "cli_xxxxxxxxxxxx"
  # 以下 3 个 secret 字段落盘时会 AES-GCM 加密
  app_secret: "ENC:<base64>"
  verification_token: "ENC:<base64>"
  encrypt_key: "ENC:<base64>"
  # 机器人在群里的名字,用于 @ 识别
  bot_name: "ClaudeBot"
  # 回调路径(默认即可,飞书后台需填 http://<ngrok>/webhook/feishu
  # 或使用飞书长连接模式则无需外网可达)
  webhook_path: "/webhook/feishu"

router:
  # 触发桥接的关键词前缀,符合该前缀的消息才会被处理
  trigger_prefix: "#"
  # 关键词白名单(空数组表示不限制)
  allow_keywords: []
  # 黑名单(出现即拒绝)
  deny_keywords: ["rm -rf", "sudo", "format"]
  # 单条指令默认超时
  default_timeout_seconds: 300

claude:
  # claude CLI 可执行文件路径。为空则走 PATH
  binary: ""
  # 每个项目子进程的公共启动参数(项目可覆盖)
  common_args:
    - "-p"
    - "--output-format"
    - "stream-json"
  # 崩溃重启上限(连续),超过则熔断
  max_restarts: 5
  # 熔断窗口;窗口内达到 max_restarts 即熔断
  restart_window_seconds: 600

projects:
  - name: "proj-a"
    path: "D:/code/proj-a"
    args: []                # 覆盖 claude.common_args,可选
    timeout_seconds: 300    # 覆盖 router.default_timeout_seconds,可选
    enabled: true
  - name: "proj-b"
    path: "D:/code/proj-b"
    enabled: true

logging:
  level: "INFO"             # DEBUG / INFO / WARN / ERROR
  dir: "./logs"
  max_size_mb: 50
  max_age_days: 14
  max_backups: 10
```

## 二、字段约束

| 字段 | 必填 | 校验 |
|------|------|------|
| `server.bind` | Y | 合法 IP;`127.0.0.1` 外需同时配置 `auth_password` |
| `server.port` | Y | 1024 ~ 65535;启动时检测端口占用 |
| `feishu.app_id` / `app_secret` | Y (运行期) | 非空;保存时调 `test-feishu` 做一次凭据验证 |
| `router.trigger_prefix` | N | 长度 ≥ 1 |
| `projects[].name` | Y | 唯一,`^[a-zA-Z0-9_-]+$` |
| `projects[].path` | Y | 目录必须存在且可读 |
| `projects[].enabled` | Y | true/false |
| `claude.binary` | N | 非空时必须可执行;为空回退到 PATH 查找 |
| `logging.level` | N | 枚举 |

## 三、加密字段

以 `ENC:` 前缀标识的字段为密文。加密方案:

- 算法:AES-256-GCM
- Key:`SHA256(MachineGUID || "cc-bridge-v1")`;MachineGUID 读 Windows 注册表 `HKLM\SOFTWARE\Microsoft\Cryptography\MachineGuid`
- 序列化:`ENC:` + base64(nonce(12B) || ciphertext || tag)
- 兼容:解密失败 / 无前缀 → 视为明文(便于用户手动编辑);下次保存自动升级为密文

安全提示:此方案只防止配置文件被随便拷走就能直接用,**不防御攻击者已拿到本机权限**的场景 —— 但这类场景下飞书 Cookie / 浏览器密码同样失守,不在本服务防御范围内。

## 四、热加载规则

| 变更字段 | 生效方式 |
|----------|----------|
| `server.bind` / `server.port` | 需重启(UI 提示) |
| `server.auth_password` | 立即生效(新连接使用新密码) |
| `feishu.*` | 立即生效(后续请求使用新值) |
| `router.*` | 立即生效 |
| `claude.common_args` / `claude.max_restarts` | 对已运行进程不生效,重启该进程后生效 |
| `projects[].path` / `args` | 自动重启对应子进程 |
| `projects[].enabled` | true→false 停止;false→true 启动 |
| `logging.level` | 立即生效 |
| `logging.dir` | 需重启 |
