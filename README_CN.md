# jdev

**面向 AI Agent 与开发者的跨平台、零侵入 Java（8 / 11 / 17 / 21 / 25+）多模块热更新与 CPU 空轮询自愈守护工具。**

[English README](README.md)

`jdev` 采用纯 Go 标准库（`CGO_ENABLED=0`）结合内置轻量 Java Instrumentation 探针实现，无需修改业务项目 `pom.xml` 或添加 `spring-boot-devtools`，开箱支持全系列 Spring Boot（1.x / 2.x / 3.x / 4.x，含 Tomcat / Jetty / Undertow / WebFlux Netty 及无端口后台 Worker）、Maven 单模块/多模块工程、多项目并行、多 Java 版本并行以及 Windows / macOS / Linux 三端运行。

## 核心特性

- **零侵入多模块直连**：自动递归解析 `pom.xml` 模块拓扑、启动模块、主类与端口，无需每次跨子模块执行 `mvn install`；运行时自动生成 `.jdev/.gitignore`（`*`），不污染业务仓库 `git status`。
- **双层自动热更新**：
  - **毫秒级原地字节码热替换（`HOTSWAP`）**：仅方法体改动时通过 `Instrumentation.redefineClasses` 原子热替换，不断连接、不掉 SSE 流与注册中心；若检测到 JetBrains Runtime（`-XX:+AllowEnhancedClassRedefinition`）或 DCEVM（`-XXaltjvm=dcevm`），自动解锁**增删方法/字段**的原地零停机热替换。
  - **自动回退优雅重启（`GRACEFUL_RESTART`）**：内置字节码结构与常量池解析，检测到 Spring / MyBatis / Jakarta 注解变更、类结构变更（普通 JDK）、`*Mapper.xml`、`*.yml` 或 `pom.xml` 改动时自动切换优雅重启（排空请求、执行 `@PreDestroy`、注销 Nacos）。
- **AI Agent 友好控制流**：
  - `jdev wait` 在调用瞬间同步刷新文件扫描与防抖窗口（消除写文件后立刻调用的竞态），阻塞等待增量编译 + 热替换/重启 + HTTP 探针就绪；若编译失败立即返回精简报错行并以非零码退出。
  - 支持 `jdev status --json`、`jdev logs --since-reload --errors`、`jdev ps --json`，极大节省 Agent 上下文 Token。
- **多项目并行与多 Java 版本并行**：
  - 全局实例注册中心（`~/.jdev/instances`）与全局 JDK 清单缓存（`jdev jdks`），跨目录通过 `--target <项目名|实例名|端口>` 直接查看或等待任意微服务。
  - 系统级跨进程编译文件锁 + 实例私有字节码镜像（`.jdev/instances/<name>/classes`）+ 跨版本 `JAVA_TOOL_OPTIONS` / `MAVEN_OPTS` 参数自动净化，支持同一单仓并行运行多个微服务，甚至在同一目录下并行运行 **Java 8 与 Java 17/21 实例**对比验证（杜绝 `UnsupportedClassVersionError` 与 Windows 文件锁争用）。
- **JDK 空轮询与 CPU 跑满自动优雅自愈**：
  - 精准识别 Windows JDK 8 在切换 TUN 虚拟网卡时回环唤醒连接断开引发的 `WindowsSelectorImpl`（`poll0` / `resetWakeupSocket0` / `doSelect`）死循环空转（兼容 Linux/macOS `EPoll`/`KQueue` 异常空轮询），并提供通用持续高 CPU（默认 `>= 85%` 持续 `20s`）兜底。
  - 触发后自动将线程 CPU 快照与 `jstack` 落盘至 `.jdev/logs/watchdog-*.log`，随后执行优雅重启；自动探测局域网 IP 时过滤 Clash / Surge / FlClash TUN（`198.18.0.0/15`、`utun*`、`docker*` 等虚拟网卡）。

## 安装

### 通过 `go install`（Go 1.22+）

```bash
go install github.com/bestK/jdev@latest
```

### 下载预编译二进制

从 [GitHub Releases](https://github.com/bestK/jdev/releases) 下载对应系统架构（Windows / macOS / Linux，amd64 / arm64）的压缩包，将 `jdev`（Windows 为 `jdev.exe`）放入 `PATH` 即可。

## 快速上手

在任意 Maven Java 项目目录下执行：

```bash
# 后台启动（加 --replace 可优雅接管目标端口上已有的旧 Java 进程）
jdev start --replace

# Agent 修改代码后阻塞等待增量编译 + 热替换/重启完成
jdev wait

# 查看结构化状态与本轮热更新后的日志
jdev status --json
jdev logs --since-reload

# 优雅停止
jdev stop
```

## 多项目与多版本并行示例

```bash
# 查看本机已安装的各版本 JDK 及增强热替换支持情况
jdev jdks

# 查看全机所有运行中的 Java 实例
jdev ps

# 单仓多微服务并行启动
jdev start --module order-web
jdev start --module admin-web

# 同项目（或多 Git Worktree）并行启动多版本/灰度实例
jdev start --name main-j8    --java-version 8
jdev start --name canary-j17 --java-version 17 --auto-port --no-nacos

# 跨项目定向或全机批量等待/停止
jdev status --target 8080
jdev wait   --global --all
jdev stop   --global --all
```

## 开源协议

[MIT](LICENSE)
