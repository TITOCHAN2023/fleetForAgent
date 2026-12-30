package cc.ginfo.fleet.bridge

import android.content.Context
import android.os.SystemClock
import android.util.Log
import org.json.JSONObject
import java.io.File
import java.io.FileOutputStream
import java.net.HttpURLConnection
import java.net.URL
import java.util.concurrent.TimeUnit

/**
 * Runs the built-in Fleet agent: the Go binary packaged as
 * lib/<abi>/libfleet.so, executed from the app's native library directory
 * (the one place an app may exec its own code from). The agent runs as a
 * child process of this app, restarted with backoff when it exits, and is
 * configured through its environment (see agent/embedded.go).
 */
object AgentProcess {
    private const val TAG = "FleetAgent"
    private const val LIB = "libfleet.so"
    private const val LOG_MAX = 1L shl 20 // rotate agent.log at 1 MiB
    private const val BACKOFF_MIN_MS = 2_000L
    private const val BACKOFF_MAX_MS = 60_000L
    private const val HEALTHY_RUN_MS = 60_000L
    const val SETTINGS_PORT = BridgeConfig.AGENT_WAKE_PORT

    private val lock = Object()
    private var supervisor: Thread? = null
    private var process: Process? = null

    @Volatile var restarts = 0
        private set

    @Volatile var lastExit: String = ""
        private set

    /** The packaged agent binary, or null in a build without one. */
    fun binary(ctx: Context): File? =
        File(ctx.applicationInfo.nativeLibraryDir, LIB).takeIf { it.isFile && it.canExecute() }

    fun home(ctx: Context): File = File(ctx.filesDir, "fleet").apply { mkdirs() }

    fun logFile(ctx: Context): File = File(home(ctx), "agent.log")

    fun running(): Boolean = synchronized(lock) { process?.isAlive == true }

    /** Starts or stops the agent to match [AgentConfig]. Safe to call often. */
    fun sync(ctx: Context) {
        val app = ctx.applicationContext
        if (AgentConfig.enabled(app) && AgentConfig.configured(app) && binary(app) != null) {
            start(app)
        } else {
            stop()
        }
    }

    /** Applies new settings: the agent reads them only at start. */
    fun restart(ctx: Context) {
        stop()
        sync(ctx)
    }

    private fun start(ctx: Context) {
        synchronized(lock) {
            if (supervisor?.isAlive == true) return
            restarts = 0
            val t = Thread({ supervise(ctx) }, "fleet-agent-supervisor")
            t.isDaemon = true
            supervisor = t
            t.start()
        }
    }

    fun stop() {
        val t: Thread?
        val p: Process?
        synchronized(lock) {
            t = supervisor
            p = process
            supervisor = null
        }
        t?.interrupt()
        p?.let { terminate(it) }
        t?.join(5_000)
    }

    private fun terminate(p: Process) {
        p.destroy() // SIGTERM: the agent closes its hub session cleanly
        if (!p.waitFor(3, TimeUnit.SECONDS)) p.destroyForcibly()
    }

    private fun supervise(ctx: Context) {
        var backoff = BACKOFF_MIN_MS
        while (!Thread.currentThread().isInterrupted) {
            val started = SystemClock.elapsedRealtime()
            val code = try {
                runOnce(ctx)
            } catch (_: InterruptedException) {
                break
            } catch (t: Throwable) {
                Log.w(TAG, "agent failed to start", t)
                lastExit = "start failed: ${t.message}"
                null
            }
            if (Thread.currentThread().isInterrupted) break
            if (code != null) lastExit = "exited with code $code"
            restarts++
            if (SystemClock.elapsedRealtime() - started > HEALTHY_RUN_MS) backoff = BACKOFF_MIN_MS
            try {
                Thread.sleep(backoff)
            } catch (_: InterruptedException) {
                break
            }
            backoff = (backoff * 2).coerceAtMost(BACKOFF_MAX_MS)
        }
    }

    /** Runs the agent until it exits; returns its exit code. */
    private fun runOnce(ctx: Context): Int {
        val bin = binary(ctx) ?: throw IllegalStateException("no $LIB in this build")
        val home = home(ctx)
        writeBridgeToken(ctx, home)
        val resolv = SystemDnsSync.refresh(ctx)
        val pb = ProcessBuilder(bin.absolutePath)
            .directory(home)
            .redirectErrorStream(true)
        val env = pb.environment()
        env["HOME"] = home.absolutePath
        env["TMPDIR"] = ctx.cacheDir.absolutePath
        env["SHELL"] = "/system/bin/sh"
        env["PATH"] = "/system/bin:/system/xbin:/product/bin:/vendor/bin"
        env["FLEET_HOME"] = home.absolutePath
        env["FLEET_EMBEDDED"] = "1"
        env["FLEET_ENABLED"] = "1"
        env["FLEET_AUTO_UPDATE"] = "0"
        env["FLEET_DISABLE_RTC"] = "1"
        env["FLEET_URL"] = AgentConfig.hub(ctx)
        env["FLEET_TOKEN"] = AgentConfig.token(ctx)
        env["FLEET_PERMIT"] = AgentConfig.permit(ctx)
        AgentConfig.name(ctx).takeIf { it.isNotEmpty() }?.let { env["FLEET_NAME"] = it }
        env["FLEET_ANDROID_BRIDGE"] = "http://127.0.0.1:${BridgeConfig.DEFAULT_PORT}"
        env["FLEET_RESOLV_CONF"] = resolv.absolutePath
        env["FLEET_SETTINGS_ADDR"] = "127.0.0.1:$SETTINGS_PORT"
        env["FLEET_SETTINGS_TOKEN"] = AgentConfig.settingsToken(ctx)
        val p = pb.start()
        synchronized(lock) {
            // stop() ran between our start and now: do not leave an orphan.
            if (supervisor !== Thread.currentThread()) {
                p.destroyForcibly()
                throw InterruptedException()
            }
            process = p
        }
        try {
            p.outputStream.close()
            pump(p, logFile(ctx))
            return p.waitFor()
        } finally {
            // Only ever this run's own process: a newer supervisor may already
            // have started the next one.
            if (p.isAlive) p.destroyForcibly()
            synchronized(lock) { if (process === p) process = null }
        }
    }

    /** Agent output goes to agent.log; the previous file is kept as agent.log.1. */
    private fun pump(p: Process, log: File) {
        var out = FileOutputStream(log, true)
        try {
            val buf = ByteArray(8192)
            val input = p.inputStream
            while (true) {
                val n = input.read(buf)
                if (n < 0) break
                out.write(buf, 0, n)
                if (log.length() > LOG_MAX) {
                    out.close()
                    log.renameTo(File(log.parentFile, log.name + ".1"))
                    out = FileOutputStream(log, true)
                }
            }
        } catch (_: java.io.IOException) {
            // Stream closed: the process is gone.
        } finally {
            out.close()
        }
    }

    /** The agent finds FleetBridge's token in FLEET_HOME/bridge.token. */
    private fun writeBridgeToken(ctx: Context, home: File) {
        val f = File(home, "bridge.token")
        val tok = BridgeConfig.getOrCreateToken(ctx)
        if (f.isFile && f.readText().trim() == tok) return
        f.writeText(tok + "\n")
        f.setReadable(false, false)
        f.setReadable(true, true)
        f.setWritable(false, false)
        f.setWritable(true, true)
    }

    /** Last [maxBytes] of agent.log, for the settings screen. */
    fun logTail(ctx: Context, maxBytes: Int = 4096): String {
        val f = logFile(ctx)
        if (!f.isFile) return ""
        return f.inputStream().use { s ->
            val skip = (f.length() - maxBytes).coerceAtLeast(0)
            s.skip(skip)
            String(s.readBytes(), Charsets.UTF_8)
        }
    }

    /** GET or POST the agent's loopback settings API; null when unreachable. */
    fun api(ctx: Context, path: String, post: Boolean = false): JSONObject? = try {
        val conn = URL("http://127.0.0.1:$SETTINGS_PORT$path").openConnection() as HttpURLConnection
        conn.connectTimeout = 1500
        conn.readTimeout = 2500
        conn.setRequestProperty("Authorization", "Bearer " + AgentConfig.settingsToken(ctx))
        if (post) {
            conn.requestMethod = "POST"
            conn.doOutput = true
            conn.setRequestProperty("Content-Type", "application/json")
            conn.outputStream.use { it.write("{}".toByteArray()) }
        }
        try {
            if (conn.responseCode in 200..299) JSONObject(conn.inputStream.bufferedReader().readText()) else null
        } finally {
            conn.disconnect()
        }
    } catch (_: Exception) {
        null
    }
}
