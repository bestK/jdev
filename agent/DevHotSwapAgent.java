package jdev.agent;

import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;
import java.io.BufferedReader;
import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileInputStream;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.InputStreamReader;
import java.io.OutputStream;
import java.lang.instrument.ClassDefinition;
import java.lang.instrument.Instrumentation;
import java.lang.management.ManagementFactory;
import java.lang.management.ThreadInfo;
import java.lang.management.ThreadMXBean;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.Executors;

/**
 * Lightweight zero-dependency Java Agent (Java 8 through 25+) for:
 * 1. Atomic in-place bytecode HotSwap via Instrumentation.redefineClasses
 * 2. Low-overhead per-thread CPU + stack sampling to detect NIO Selector empty-poll spin bugs
 * 3. Reliable headless graceful shutdown via System.exit(0) -> JVM ShutdownHooks / Spring @PreDestroy
 */
public final class DevHotSwapAgent {
    private static volatile Instrumentation instrumentation;
    private static volatile String secretToken = "";
    private static volatile String appPackagePrefix = "";

    private DevHotSwapAgent() {}

    public static void premain(String agentArgs, Instrumentation inst) {
        instrumentation = inst;
        Map<String, String> opts = parseArgs(agentArgs);
        secretToken = opts.containsKey("token") ? opts.get("token") : "";
        if (opts.containsKey("appPkg") && !opts.get("appPkg").isEmpty()) {
            appPackagePrefix = opts.get("appPkg") + ".";
        }
        int requestedPort = 0;
        if (opts.containsKey("port")) {
            try {
                requestedPort = Integer.parseInt(opts.get("port"));
            } catch (NumberFormatException ignored) {
                requestedPort = 0;
            }
        }
        String portFile = opts.get("portFile");

        ThreadMXBean tmx = ManagementFactory.getThreadMXBean();
        if (tmx.isThreadCpuTimeSupported() && !tmx.isThreadCpuTimeEnabled()) {
            try {
                tmx.setThreadCpuTimeEnabled(true);
            } catch (SecurityException ignored) {
            }
        }

        try {
            HttpServer server = HttpServer.create(new InetSocketAddress("127.0.0.1", requestedPort), 16);
            server.setExecutor(Executors.newSingleThreadExecutor(r -> {
                Thread t = new Thread(r, "jdev-hotswap-agent");
                t.setDaemon(true);
                return t;
            }));
            server.createContext("/ping", DevHotSwapAgent::handlePing);
            server.createContext("/redefine", DevHotSwapAgent::handleRedefine);
            server.createContext("/diag", DevHotSwapAgent::handleDiag);
            server.createContext("/shutdown", DevHotSwapAgent::handleShutdown);
            server.start();

            int boundPort = server.getAddress().getPort();
            if (portFile != null && !portFile.isEmpty()) {
                writePortFile(portFile, boundPort);
            }
        } catch (IOException e) {
            System.err.println("[jdev-agent] Failed to start local agent server: " + e.getMessage());
        }
    }

    private static boolean checkAuth(HttpExchange ex) throws IOException {
        if (!secretToken.isEmpty()) {
            String got = ex.getRequestHeaders().getFirst("X-Jdev-Token");
            if (!secretToken.equals(got)) {
                reply(ex, 403, "FORBIDDEN\n");
                return false;
            }
        }
        return true;
    }

    private static void handlePing(HttpExchange ex) throws IOException {
        if (!checkAuth(ex)) {
            return;
        }
        String runtimeName = ManagementFactory.getRuntimeMXBean().getName();
        int loaded = instrumentation != null ? instrumentation.getAllLoadedClasses().length : 0;
        reply(ex, 200, "OK\t" + runtimeName + "\t" + loaded + "\n");
    }

    private static void handleRedefine(HttpExchange ex) throws IOException {
        if (!checkAuth(ex)) {
            return;
        }
        if (!"POST".equalsIgnoreCase(ex.getRequestMethod())) {
            reply(ex, 405, "METHOD_NOT_ALLOWED\n");
            return;
        }
        if (instrumentation == null || !instrumentation.isRedefineClassesSupported()) {
            reply(ex, 409, "NEEDS_RESTART\tInstrumentation redefineClasses not supported\n");
            return;
        }

        List<String[]> entries = new ArrayList<>();
        try (BufferedReader reader = new BufferedReader(
                new InputStreamReader(ex.getRequestBody(), StandardCharsets.UTF_8))) {
            String line;
            while ((line = reader.readLine()) != null) {
                line = line.trim();
                if (line.isEmpty()) {
                    continue;
                }
                int tab = line.indexOf('\t');
                if (tab <= 0 || tab >= line.length() - 1) {
                    reply(ex, 400, "BAD_REQUEST\tInvalid line: " + line + "\n");
                    return;
                }
                entries.add(new String[] {line.substring(0, tab), line.substring(tab + 1)});
            }
        }

        if (entries.isEmpty()) {
            reply(ex, 200, "OK\t0\t0\n");
            return;
        }

        Map<String, List<Class<?>>> loadedByName = new HashMap<>();
        for (Class<?> cls : instrumentation.getAllLoadedClasses()) {
            if (cls == null || cls.isArray() || cls.isPrimitive()) {
                continue;
            }
            String name = cls.getName();
            loadedByName.computeIfAbsent(name, k -> new ArrayList<>(1)).add(cls);
        }

        List<ClassDefinition> definitions = new ArrayList<>();
        int unloadedCount = 0;
        int redefinedClasses = 0;

        try {
            for (String[] entry : entries) {
                String className = entry[0];
                String filePath = entry[1];
                byte[] bytecode = readAllBytes(new File(filePath));
                List<Class<?>> targets = loadedByName.get(className);
                if (targets == null || targets.isEmpty()) {
                    unloadedCount++;
                    continue;
                }
                for (Class<?> target : targets) {
                    if (!instrumentation.isModifiableClass(target)) {
                        reply(ex, 409, "NEEDS_RESTART\tUnmodifiable class: " + className + "\n");
                        return;
                    }
                    definitions.add(new ClassDefinition(target, bytecode));
                }
                redefinedClasses++;
            }

            if (!definitions.isEmpty()) {
                instrumentation.redefineClasses(definitions.toArray(new ClassDefinition[0]));
            }
            reply(ex, 200, "OK\t" + redefinedClasses + "\t" + unloadedCount + "\n");
        } catch (Throwable t) {
            String msg = t.getClass().getSimpleName() + ": " + (t.getMessage() == null ? "" : t.getMessage());
            msg = msg.replace('\r', ' ').replace('\n', ' ');
            reply(ex, 409, "NEEDS_RESTART\t" + msg + "\n");
        }
    }

    private static void handleDiag(HttpExchange ex) throws IOException {
        if (!checkAuth(ex)) {
            return;
        }
        ThreadMXBean tmx = ManagementFactory.getThreadMXBean();
        long[] ids = tmx.getAllThreadIds();
        ThreadInfo[] infos = tmx.getThreadInfo(ids, 24);
        long nowNanos = System.nanoTime();

        StringBuilder sb = new StringBuilder(4096);
        int activeBizThreads = 0;
        for (int i = 0; i < ids.length; i++) {
            ThreadInfo info = infos[i];
            if (info == null) {
                continue;
            }
            long tid = info.getThreadId();
            if (tid == Thread.currentThread().getId()) {
                continue;
            }
            String name = sanitize(info.getThreadName());
            Thread.State state = info.getThreadState();
            long cpuNs = tmx.isThreadCpuTimeSupported() ? tmx.getThreadCpuTime(tid) : -1L;

            boolean selectorSpinFrame = false;
            boolean ioReactorFrame = false;
            boolean bizActiveFrame = false;
            StringBuilder framesBuf = new StringBuilder(256);
            StackTraceElement[] stack = info.getStackTrace();
            for (int j = 0; j < stack.length; j++) {
                StackTraceElement ste = stack[j];
                String cls = ste.getClassName();
                String mth = ste.getMethodName();
                if (cls.contains("WindowsSelectorImpl")) {
                    if ("poll0".equals(mth) || "resetWakeupSocket0".equals(mth)
                            || "resetWakeupSocket".equals(mth) || "doSelect".equals(mth)
                            || "access$400".equals(mth)) {
                        selectorSpinFrame = true;
                    }
                } else if (cls.contains("EPollSelectorImpl") || cls.contains("EPollArrayWrapper")
                        || cls.contains("KQueueSelectorImpl") || cls.contains("KQueueArrayWrapper")) {
                    if ("epollWait".equals(mth) || "kevent0".equals(mth) || "doSelect".equals(mth)) {
                        selectorSpinFrame = true;
                    }
                }
                if (cls.contains("AbstractIOReactor") || cls.contains("BaseIOReactor")
                        || cls.contains("NioEventLoop")) {
                    ioReactorFrame = true;
                }
                if (!appPackagePrefix.isEmpty() && cls.startsWith(appPackagePrefix)
                        && state == Thread.State.RUNNABLE) {
                    bizActiveFrame = true;
                }
                if (j < 12) {
                    if (framesBuf.length() > 0) {
                        framesBuf.append(" <- ");
                    }
                    framesBuf.append(cls).append('.').append(mth)
                            .append(':').append(ste.getLineNumber());
                }
            }
            if (bizActiveFrame) {
                activeBizThreads++;
            }

            sb.append("THREAD\t")
                    .append(tid).append('\t')
                    .append(cpuNs).append('\t')
                    .append(state.name()).append('\t')
                    .append(selectorSpinFrame ? '1' : '0').append('\t')
                    .append(ioReactorFrame ? '1' : '0').append('\t')
                    .append(name).append('\t')
                    .append(framesBuf)
                    .append('\n');
        }
        String header = "NOW\t" + nowNanos + "\t" + activeBizThreads + "\n";
        reply(ex, 200, header + sb.toString());
    }

    private static void handleShutdown(HttpExchange ex) throws IOException {
        if (!checkAuth(ex)) {
            return;
        }
        if (!"POST".equalsIgnoreCase(ex.getRequestMethod())) {
            reply(ex, 405, "METHOD_NOT_ALLOWED\n");
            return;
        }
        reply(ex, 200, "SHUTTING_DOWN\n");
        Thread exitThread = new Thread(() -> {
            try {
                Thread.sleep(60L);
            } catch (InterruptedException ignored) {
            }
            System.exit(0);
        }, "jdev-graceful-shutdown");
        exitThread.setDaemon(false);
        exitThread.start();
    }

    private static void writePortFile(String path, int port) throws IOException {
        File target = new File(path);
        File parent = target.getParentFile();
        if (parent != null && !parent.exists()) {
            parent.mkdirs();
        }
        try (FileOutputStream out = new FileOutputStream(target)) {
            out.write((Integer.toString(port) + "\n").getBytes(StandardCharsets.UTF_8));
            out.getFD().sync();
        }
    }

    private static byte[] readAllBytes(File f) throws IOException {
        try (InputStream in = new FileInputStream(f);
                ByteArrayOutputStream bos = new ByteArrayOutputStream((int) Math.max(1024L, f.length()))) {
            byte[] buf = new byte[8192];
            int n;
            while ((n = in.read(buf)) != -1) {
                bos.write(buf, 0, n);
            }
            return bos.toByteArray();
        }
    }

    private static String sanitize(String s) {
        if (s == null) {
            return "";
        }
        return s.replace('\t', ' ').replace('\r', ' ').replace('\n', ' ');
    }

    private static Map<String, String> parseArgs(String args) {
        Map<String, String> map = new HashMap<>();
        if (args == null || args.trim().isEmpty()) {
            return map;
        }
        for (String part : args.split(",")) {
            int eq = part.indexOf('=');
            if (eq > 0) {
                map.put(part.substring(0, eq).trim(), part.substring(eq + 1).trim());
            }
        }
        return map;
    }

    private static void reply(HttpExchange ex, int code, String body) throws IOException {
        byte[] bytes = body.getBytes(StandardCharsets.UTF_8);
        ex.getResponseHeaders().set("Content-Type", "text/plain; charset=utf-8");
        ex.sendResponseHeaders(code, bytes.length);
        try (OutputStream os = ex.getResponseBody()) {
            os.write(bytes);
        }
    }
}
