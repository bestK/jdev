# jdev

**Agent-friendly, zero-intrusion Java (8 / 11 / 17 / 21 / 25+) hot-reload & CPU-spin self-healing dev supervisor.**

[中文文档](README_CN.md)

`jdev` is a single-binary, zero-dependency Go supervisor with an embedded Java Instrumentation agent designed for modern AI coding agents (Claude Code, BaoCode, Cursor, Windsurf) and human developers working across Spring Boot (1.x / 2.x / 3.x / 4.x, Servlet Tomcat/Jetty/Undertow, WebFlux Netty, and non-web workers), multi-module Maven repositories, multiple microservices, and multiple Java versions simultaneously.

## Why `jdev`?

- **Zero `pom.xml` Intrusion**: No `spring-boot-devtools` dual-classloader bugs, no manual IDE recompile triggers, and no `mvn install` needed across multi-module Maven projects. All workspace modules' compiled classes are staged and placed ahead of cached third-party JARs automatically.
- **Two-Tier Hot Update**:
  - **Sub-second In-Place JVM HotSwap (`HOTSWAP`)**: Method-body edits hot-swap atomically in `< 50ms` via `Instrumentation.redefineClasses` without dropping TCP connections, SSE streams, caches, or service discovery registrations. Automatically unlocks **structural HotSwap** (adding/removing methods & fields in place) when running on JetBrains Runtime (`-XX:+AllowEnhancedClassRedefinition`) or DCEVM (`-XXaltjvm=dcevm`).
  - **Automatic Graceful Restart Fallback (`GRACEFUL_RESTART`)**: Constant-pool-aware bytecode inspection detects changes to Spring/MyBatis/Jakarta runtime annotations, class schemas (on stock JVMs), `*Mapper.xml`, `*.yml`/`*.properties`, or `pom.xml`, seamlessly falling back to a graceful restart (`@PreDestroy`, Tomcat request draining, Nacos deregistration).
- **Built for AI Agents**:
  - `jdev wait` flushes file-watcher debounce synchronously (race-free even 1ms after an agent writes files) and blocks until incremental compilation + HotSwap/Restart + HTTP readiness finishes—or exits `1` with concise compiler error lines.
  - `jdev status --json`, `jdev logs --since-reload --errors`, and `jdev ps --json` give agents structured feedback with minimal token overhead.
- **Multi-Project & Multi-Java-Version Parallelism**:
  - Machine-wide instance registry (`~/.jdev/instances`) and cached JDK inventory (`jdev jdks`) across Java 8, 11, 17, 21, and 25+.
  - Cross-process compile locks + per-instance isolated bytecode staging (`.jdev/instances/<name>/classes`) allow running multiple microservices in one monorepo—or even **Java 8 and Java 21 instances side-by-side in the same working tree**—without `UnsupportedClassVersionError`, Windows file locks, or `JAVA_TOOL_OPTIONS` flag clashes.
- **JDK NIO Selector Empty-Poll Spin & Runaway CPU Watchdog**:
  - Detects the classic Windows JDK 8 `WindowsSelectorImpl` (`poll0` / `resetWakeupSocket0` / `doSelect`) infinite empty-poll spin (commonly triggered when TUN/VPN virtual NICs reset local loopback wakeup sockets in Apache `httpcore-nio` / older NIO clients), as well as Linux/macOS `EPoll`/`KQueue` spins and general sustained CPU pegging.
  - Captures thread CPU + `jstack` diagnostics to `.jdev/logs/watchdog-*.log` and triggers an automatic **graceful restart**.
- **Cross-Platform**: Native support for **Windows**, **macOS** (Apple Silicon & Intel), and **Linux** (x64 & ARM64) with `CGO_ENABLED=0`.

## Installation

### Via `go install` (Go 1.22+)

```bash
go install github.com/bestK/jdev@latest
```

### Prebuilt Binaries

Download the archive for your OS/architecture from [GitHub Releases](https://github.com/bestK/jdev/releases) and place `jdev` (`jdev.exe` on Windows) in your `PATH`.

## Quick Start

Run inside any single-module or multi-module Maven project:

```bash
# Start background daemon (auto-discovers modules, mainClass, JDK version & HTTP port)
jdev start

# After editing Java files (AI agent workflow):
jdev wait

# Inspect live status or recent logs since the latest reload
jdev status --json
jdev logs --since-reload
jdev logs --errors

# Gracefully stop
jdev stop
```

> `jdev` stores local caches and logs under `<project>/.jdev/` and automatically creates `.jdev/.gitignore` (`*`), so your repository's `git status` stays clean without editing `.gitignore`.

## Multi-Project & Multi-Version Parallel Workflow

```bash
# List all installed JDKs and Enhanced HotSwap capabilities (JBR / DCEVM)
jdev jdks

# List all running Java dev instances across all projects & Java versions on this machine
jdev ps

# Run multiple microservices in the same monorepo simultaneously
jdev start --module order-web
jdev start --module admin-web

# Run parallel Java 8 and Java 17/21 instances in the same repo (or across git worktrees)
jdev start --name main-j8    --java-version 8
jdev start --name canary-j17 --java-version 17 --auto-port --no-nacos

# Target any project/instance from anywhere without changing directories
jdev status --target 8080
jdev logs   --target order-web --since-reload
jdev wait   --global --all
jdev stop   --global --all
```

## CLI Reference

| Command | Description |
| --- | --- |
| `jdev [run]` | Run supervisor in the foreground (`Ctrl+C` triggers graceful shutdown) |
| `jdev start` | Start detached background daemon and block until `READY` (`--replace` takes over an existing unmanaged Java process on the target port) |
| `jdev ps` | List all active `jdev` instances across all workspaces on the machine |
| `jdev jdks` | Discover and list all installed JDKs (`--refresh` forces rescan) |
| `jdev wait` | Flush pending edits immediately and block until HotSwap or Graceful Restart completes |
| `jdev status` | Show live state, PID, Java version, reload counts, CPU%, and build errors |
| `jdev logs` | View UTF-8 logs (`--since-reload`, `--errors`, `--follow`, `--lines N`) |
| `jdev reload` | Trigger immediate incremental compile + HotSwap (with graceful restart fallback) |
| `jdev restart` | Trigger immediate incremental compile + full graceful restart |
| `jdev stop` | Gracefully stop targeted instance(s) (`--name`, `--target`, `--all`, `--global`) |
| `jdev warmup` | Verify auto-discovered Maven topology and pre-warm agent JAR & classpath cache |

## License

[MIT](LICENSE)
