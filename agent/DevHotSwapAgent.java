package jdev.agent;

import java.io.BufferedInputStream;
import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileInputStream;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.lang.instrument.ClassDefinition;
import java.lang.instrument.Instrumentation;
import java.lang.management.ManagementFactory;
import java.lang.management.ThreadInfo;
import java.lang.management.ThreadMXBean;
import java.net.InetAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;

/**
 * Lightweight zero-dependency Java Agent (Java 8 through 25+) for:
 * 1. Atomic in-place bytecode HotSwap via Instrumentation.redefineClasses
 * 2. Low-overhead per-thread CPU + stack sampling to detect NIO Selector empty-poll spin bugs
 * 3. Reliable headless graceful shutdown via System.exit(0) -> JVM ShutdownHooks / Spring @PreDestroy
 *
 * Uses a pure blocking java.net.ServerSocket (no com.sun.net.httpserver / no NIO Selector)
 * so the agent itself never allocates a WindowsSelectorImpl loopback pipe or triggers JDK 8
 * selector empty-poll spin bugs, and works even on minimal jlink runtimes without jdk.httpserver.
 */
public final class DevHotSwapAgent {
    private static final int MAX_HEADER_COUNT = 64;
    private static final int MAX_LINE_BYTES = 8192;
    private static final int MAX_BODY_BYTES = 4 * 1024 * 1024;
    private static final int SOCKET_TIMEOUT_MS = 5000;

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
            final ServerSocket server = new ServerSocket(
                    requestedPort, 16, InetAddress.getByName("127.0.0.1"));
            int boundPort = server.getLocalPort();

            Thread acceptThread = new Thread(() -> acceptLoop(server), "jdev-hotswap-agent");
            acceptThread.setDaemon(true);
            acceptThread.start();

            if (portFile != null && !portFile.isEmpty()) {
                writePortFile(portFile, boundPort);
            }
        } catch (IOException e) {
            System.err.println("[jdev-agent] Failed to start local agent server: " + e.getMessage());
        }
    }

    private static void acceptLoop(ServerSocket server) {
        while (!server.isClosed()) {
            Socket sock = null;
            try {
                sock = server.accept();
                handleConnection(sock);
            } catch (IOException e) {
                if (server.isClosed()) {
                    return;
                }
            } catch (Throwable ignored) {
            } finally {
                if (sock != null) {
                    try {
                        sock.close();
                    } catch (IOException ignored) {
                    }
                }
            }
        }
    }

    private static void handleConnection(Socket sock) throws IOException {
        sock.setSoTimeout(SOCKET_TIMEOUT_MS);
        BufferedInputStream in = new BufferedInputStream(sock.getInputStream(), 8192);
        OutputStream out = sock.getOutputStream();

        String requestLine = readHttpLine(in);
        if (requestLine == null || requestLine.isEmpty()) {
            return;
        }
        String[] parts = requestLine.split(" ");
        if (parts.length < 2) {
            writeResponse(out, 400, "BAD_REQUEST\n");
            return;
        }
        String method = parts[0].trim();
        String rawPath = parts[1].trim();
        int qIdx = rawPath.indexOf('?');
        String path = qIdx >= 0 ? rawPath.substring(0, qIdx) : rawPath;

        Map<String, String> headers = new HashMap<>();
        int headerCount = 0;
        String line;
        while ((line = readHttpLine(in)) != null && !line.isEmpty()) {
            if (++headerCount > MAX_HEADER_COUNT) {
                writeResponse(out, 431, "HEADER_FIELDS_TOO_LARGE\n");
                return;
            }
            int colon = line.indexOf(':');
            if (colon > 0) {
                String name = line.substring(0, colon).trim().toLowerCase(Locale.ROOT);
                String val = line.substring(colon + 1).trim();
                headers.put(name, val);
            }
        }

        int contentLength = 0;
        if (headers.containsKey("content-length")) {
            try {
                contentLength = Integer.parseInt(headers.get("content-length"));
            } catch (NumberFormatException e) {
                writeResponse(out, 400, "BAD_CONTENT_LENGTH\n");
                return;
            }
            if (contentLength < 0 || contentLength > MAX_BODY_BYTES) {
                writeResponse(out, 413, "PAYLOAD_TOO_LARGE\n");
                return;
            }
        }

        byte[] body = contentLength > 0 ? readExactBytes(in, contentLength) : new byte[0];

        if (!secretToken.isEmpty()) {
            String got = headers.get("x-jdev-token");
            if (!secretToken.equals(got)) {
                writeResponse(out, 403, "FORBIDDEN\n");
                return;
            }
        }

        if ("/ping".equals(path)) {
            handlePing(out);
        } else if ("/redefine".equals(path)) {
            handleRedefine(method, body, out);
        } else if ("/diag".equals(path)) {
            handleDiag(out);
        } else if ("/shutdown".equals(path)) {
            handleShutdown(method, out);
        } else {
            writeResponse(out, 404, "NOT_FOUND\n");
        }
    }

    private static String readHttpLine(InputStream in) throws IOException {
        ByteArrayOutputStream bos = new ByteArrayOutputStream(128);
        int b;
        while ((b = in.read()) != -1) {
            if (b == '\n') {
                break;
            }
            if (b == '\r') {
                continue;
            }
            if (bos.size() >= MAX_LINE_BYTES) {
                throw new IOException("HTTP line exceeds limit");
            }
            bos.write(b);
        }
        if (b == -1 && bos.size() == 0) {
            return null;
        }
        return new String(bos.toByteArray(), StandardCharsets.UTF_8);
    }

    private static byte[] readExactBytes(InputStream in, int length) throws IOException {
        byte[] buf = new byte[length];
        int offset = 0;
        while (offset < length) {
            int n = in.read(buf, offset, length - offset);
            if (n == -1) {
                throw new IOException("Unexpected EOF while reading HTTP body");
            }
            offset += n;
        }
        return buf;
    }

    private static void handlePing(OutputStream out) throws IOException {
        String runtimeName = ManagementFactory.getRuntimeMXBean().getName();
        int loaded = instrumentation != null ? instrumentation.getAllLoadedClasses().length : 0;
        writeResponse(out, 200, "OK\t" + runtimeName + "\t" + loaded + "\n");
    }

    private static void handleRedefine(String method, byte[] bodyBytes, OutputStream out) throws IOException {
        if (!"POST".equalsIgnoreCase(method)) {
            writeResponse(out, 405, "METHOD_NOT_ALLOWED\n");
            return;
        }
        if (instrumentation == null || !instrumentation.isRedefineClassesSupported()) {
            writeResponse(out, 409, "NEEDS_RESTART\tInstrumentation redefineClasses not supported\n");
            return;
        }

        String text = new String(bodyBytes, StandardCharsets.UTF_8);
        List<String[]> entries = new ArrayList<>();
        for (String rawLine : text.split("\n")) {
            String line = rawLine.trim();
            if (line.isEmpty()) {
                continue;
            }
            int tab = line.indexOf('\t');
            if (tab <= 0 || tab >= line.length() - 1) {
                writeResponse(out, 400, "BAD_REQUEST\tInvalid line: " + line + "\n");
                return;
            }
            entries.add(new String[] {line.substring(0, tab), line.substring(tab + 1)});
        }

        if (entries.isEmpty()) {
            writeResponse(out, 200, "OK\t0\t0\n");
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
                        writeResponse(out, 409, "NEEDS_RESTART\tUnmodifiable class: " + className + "\n");
                        return;
                    }
                    definitions.add(new ClassDefinition(target, bytecode));
                }
                redefinedClasses++;
            }

            if (!definitions.isEmpty()) {
                instrumentation.redefineClasses(definitions.toArray(new ClassDefinition[0]));
            }
            writeResponse(out, 200, "OK\t" + redefinedClasses + "\t" + unloadedCount + "\n");
        } catch (Throwable t) {
            String msg = t.getClass().getSimpleName() + ": " + (t.getMessage() == null ? "" : t.getMessage());
            msg = msg.replace('\r', ' ').replace('\n', ' ');
            writeResponse(out, 409, "NEEDS_RESTART\t" + msg + "\n");
        }
    }

    private static void handleDiag(OutputStream out) throws IOException {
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
        writeResponse(out, 200, header + sb.toString());
    }

    private static void handleShutdown(String method, OutputStream out) throws IOException {
        if (!"POST".equalsIgnoreCase(method)) {
            writeResponse(out, 405, "METHOD_NOT_ALLOWED\n");
            return;
        }
        writeResponse(out, 200, "SHUTTING_DOWN\n");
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

    private static String reasonPhrase(int code) {
        switch (code) {
            case 200:
                return "OK";
            case 400:
                return "Bad Request";
            case 403:
                return "Forbidden";
            case 404:
                return "Not Found";
            case 405:
                return "Method Not Allowed";
            case 409:
                return "Conflict";
            case 413:
                return "Payload Too Large";
            case 431:
                return "Request Header Fields Too Large";
            default:
                return "Error";
        }
    }

    private static void writeResponse(OutputStream out, int code, String body) throws IOException {
        byte[] bytes = body.getBytes(StandardCharsets.UTF_8);
        String header = "HTTP/1.1 " + code + " " + reasonPhrase(code) + "\r\n"
                + "Content-Type: text/plain; charset=utf-8\r\n"
                + "Content-Length: " + bytes.length + "\r\n"
                + "Connection: close\r\n\r\n";
        out.write(header.getBytes(StandardCharsets.US_ASCII));
        out.write(bytes);
        out.flush();
    }
}
