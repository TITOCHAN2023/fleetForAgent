package cc.ginfo.fleet.bridge

import android.content.Context
import android.os.BatteryManager
import android.os.Build
import android.view.WindowManager
import org.json.JSONArray
import org.json.JSONObject
import java.io.BufferedInputStream
import java.io.ByteArrayOutputStream
import java.io.OutputStream
import java.net.InetAddress
import java.net.ServerSocket
import java.net.Socket
import java.net.URLDecoder
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicBoolean

/** What this bridge build can do; the agent reads it from /v1/health. */
private val FEATURES = listOf("scaled_capture", "idle", "confirm", "elements", "element_refs")

class BridgeHttpServer(
    private val ctx: Context,
    private val port: Int = BridgeConfig.DEFAULT_PORT,
) {
    private val running = AtomicBoolean(false)
    private var serverSocket: ServerSocket? = null
    private val pool = Executors.newFixedThreadPool(8)

    fun start() {
        if (!running.compareAndSet(false, true)) return
        val ss = ServerSocket(port, 16, InetAddress.getByName("127.0.0.1"))
        serverSocket = ss
        Thread({
            while (running.get()) {
                val client = try {
                    ss.accept()
                } catch (_: Throwable) {
                    break
                }
                pool.execute { handleClient(client) }
            }
        }, "fleet-bridge-accept").apply {
            isDaemon = true
            start()
        }
    }

    fun stop() {
        if (!running.compareAndSet(true, false)) return
        try {
            serverSocket?.close()
        } catch (_: Throwable) {
        }
        serverSocket = null
        pool.shutdownNow()
    }

    fun isRunning(): Boolean = running.get()

    private fun handleClient(socket: Socket) {
        socket.use { sock ->
            sock.soTimeout = 10_000
            val input = BufferedInputStream(sock.getInputStream())
            val out = sock.getOutputStream()

            val headerBytes = readHeaderBlock(input) ?: return
            val lines = headerBytes.toString(Charsets.ISO_8859_1).split("\r\n")
            if (lines.isEmpty()) return
            val parts = lines[0].split(" ")
            if (parts.size < 2) {
                writeJson(out, 400, JSONObject().put("code", "bad_request").put("error", "malformed request"))
                return
            }
            val method = parts[0].uppercase()
            val rawTarget = parts[1]
            val qIdx = rawTarget.indexOf('?')
            val path = if (qIdx >= 0) rawTarget.substring(0, qIdx) else rawTarget
            val query = parseQuery(if (qIdx >= 0) rawTarget.substring(qIdx + 1) else "")

            val headers = HashMap<String, String>()
            for (i in 1 until lines.size) {
                val colon = lines[i].indexOf(':')
                if (colon > 0) {
                    headers[lines[i].substring(0, colon).trim().lowercase()] =
                        lines[i].substring(colon + 1).trim()
                }
            }

            if (!FleetGuard.authorize(ctx, headers["authorization"])) {
                writeJson(out, 401, JSONObject().put("code", "unauthorized").put("error", "missing or invalid bearer token"))
                return
            }

            val contentLen = headers["content-length"]?.toIntOrNull() ?: 0
            if (contentLen < 0 || contentLen > 2 * 1024 * 1024) {
                writeJson(out, 413, JSONObject().put("code", "too_large").put("error", "body too large"))
                return
            }
            val bodyBytes = if (contentLen > 0) readExact(input, contentLen) else ByteArray(0)

            try {
                route(method, path, query, bodyBytes, out)
            } catch (t: Throwable) {
                writeJson(
                    out,
                    500,
                    JSONObject().put("code", "internal_error").put("error", t.message ?: t.javaClass.simpleName),
                )
            }
        }
    }

    private fun route(
        method: String,
        path: String,
        query: Map<String, String>,
        bodyBytes: ByteArray,
        out: OutputStream,
    ) {
        if (method == "GET" && path == "/v1/health") {
            val dm = ctx.resources.displayMetrics
            val bm = ctx.getSystemService(Context.BATTERY_SERVICE) as? BatteryManager
            val battery = bm?.getIntProperty(BatteryManager.BATTERY_PROPERTY_CAPACITY) ?: -1
            val resp = JSONObject()
                .put("ok", true)
                .put("paused", BridgeConfig.isPaused(ctx))
                .put("locked", FleetGuard.isDeviceLocked(ctx))
                .put("accessibility", FleetAccessibilityService.instance() != null)
                .put("notifications", FleetNotificationService.instance() != null)
                .put("fcm_ready", BridgeConfig.getPushToken(ctx).isNotEmpty())
                .put("foreground_package", FleetAccessibilityService.currentPackage().orEmpty())
                .put("width", dm.widthPixels)
                .put("height", dm.heightPixels)
                // Real screen size (screenshots are this size; displayMetrics
                // may exclude system bars).
                .put("screen_w", screenBounds().width())
                .put("screen_h", screenBounds().height())
                .put("sdk", Build.VERSION.SDK_INT)
                .put("features", JSONArray(FEATURES))
                .put("battery_pct", battery)
            writeJson(out, 200, resp)
            return
        }

        if (method == "GET" && path == "/v1/push-token") {
            val tok = FleetMessagingService.fetchTokenSync(ctx)
            if (tok.isNotEmpty()) {
                writeJson(out, 200, JSONObject().put("ok", true).put("provider", "fcm").put("token", tok))
            } else {
                writeJson(out, 503, JSONObject().put("ok", false).put("code", "fcm_unavailable").put("error", "FCM token not ready"))
            }
            return
        }

        if (method == "GET" && path == "/v1/screenshot") {
            FleetGuard.checkScreenAccess(ctx)?.let {
                writeJson(out, it.status, JSONObject().put("code", it.code).put("error", it.message))
                return
            }
            val svc = FleetAccessibilityService.instance() ?: run {
                writeJson(out, 503, JSONObject().put("code", "accessibility_off").put("error", "enable Fleet Bridge in Accessibility Settings"))
                return
            }
            val maxW = query["max_w"]?.toIntOrNull() ?: 0
            val quality = query["q"]?.toIntOrNull() ?: 82
            val format = query["fmt"] ?: if (query.containsKey("q")) "jpeg" else "png"
            val result = svc.captureScreenBytes(maxW, quality, format)
            result.fold(
                onSuccess = { (mime, bytes) -> writeBytes(out, 200, mime, bytes) },
                onFailure = { err ->
                    val msg = err.message ?: "capture failed"
                    val (status, code) = when {
                        msg.contains("FLAG_SECURE") -> 403 to "capture_failed"
                        msg.contains("rate-limited") -> 429 to "rate_limited"
                        else -> 500 to "capture_failed"
                    }
                    writeJson(out, status, JSONObject().put("code", code).put("error", msg))
                },
            )
            return
        }

        if (method == "GET" && path == "/v1/idle") {
            val svc = FleetAccessibilityService.instance() ?: run {
                writeJson(out, 503, JSONObject().put("code", "accessibility_off").put("error", "enable Fleet Bridge in Accessibility Settings"))
                return
            }
            val quiet = query["quiet_ms"]?.toLongOrNull()?.coerceIn(50L, 5_000L) ?: 300L
            val timeout = query["timeout_ms"]?.toLongOrNull()?.coerceIn(0L, 15_000L) ?: 2_000L
            writeJson(out, 200, svc.waitIdle(quiet, timeout))
            return
        }

        if (method == "POST" && path == "/v1/confirm") {
            FleetGuard.checkScreenAccess(ctx)?.let {
                writeJson(out, it.status, JSONObject().put("code", it.code).put("error", it.message))
                return
            }
            val svc = FleetAccessibilityService.instance() ?: run {
                writeJson(out, 503, JSONObject().put("code", "accessibility_off").put("error", "enable Fleet Bridge in Accessibility Settings"))
                return
            }
            val body = parseJson(bodyBytes) ?: run {
                writeJson(out, 400, JSONObject().put("code", "bad_json").put("error", "invalid JSON body"))
                return
            }
            writeJson(
                out,
                200,
                svc.confirmTap(body.optDouble("x").toFloat(), body.optDouble("y").toFloat(), body.optLong("duration_ms", 1500L)),
            )
            return
        }

        if (method == "GET" && path == "/v1/ui") {
            FleetGuard.checkScreenAccess(ctx)?.let {
                writeJson(out, it.status, JSONObject().put("code", it.code).put("error", it.message))
                return
            }
            val svc = FleetAccessibilityService.instance() ?: run {
                writeJson(out, 503, JSONObject().put("code", "accessibility_off").put("error", "enable Fleet Bridge in Accessibility Settings"))
                return
            }
            val limit = query["limit"]?.toIntOrNull()?.coerceIn(10, 400) ?: 180
            writeJson(out, 200, svc.dumpUiTree(limit))
            return
        }

        if (method == "POST" && path == "/v1/action") {
            FleetGuard.checkScreenAccess(ctx)?.let {
                writeJson(out, it.status, JSONObject().put("code", it.code).put("error", it.message))
                return
            }
            val svc = FleetAccessibilityService.instance() ?: run {
                writeJson(out, 503, JSONObject().put("code", "accessibility_off").put("error", "enable Fleet Bridge in Accessibility Settings"))
                return
            }
            val body = parseJson(bodyBytes) ?: run {
                writeJson(out, 400, JSONObject().put("code", "bad_json").put("error", "invalid JSON body"))
                return
            }
            val type = body.optString("type").trim().lowercase()
            if (type == "tap_element") {
                val ref = body.optString("ref").trim()
                val res = if (ref.isNotEmpty()) {
                    svc.tapRef(ref)
                } else {
                    svc.tapElement(body.optString("text"), body.optString("desc"), body.optString("id"), body.optInt("index", 0))
                }
                val status = when (res.optString("code")) {
                    "" -> 200
                    "bad_request" -> 400
                    "element_not_found" -> 404
                    "ambiguous_element", "stale_target" -> 409
                    else -> 422
                }
                writeJson(out, status, res)
                return
            }
            val ok = when (type) {
                "tap", "click" -> svc.tap(
                    body.optDouble("x").toFloat(),
                    body.optDouble("y").toFloat(),
                    body.optInt("count", 1),
                )
                "long_press" -> svc.longPress(
                    body.optDouble("x").toFloat(),
                    body.optDouble("y").toFloat(),
                    body.optLong("duration_ms", 650L),
                )
                "swipe", "drag" -> svc.swipe(
                    body.optDouble("x1").toFloat(),
                    body.optDouble("y1").toFloat(),
                    body.optDouble("x2").toFloat(),
                    body.optDouble("y2").toFloat(),
                    body.optLong("duration_ms", 300L),
                )
                "scroll" -> svc.scroll(
                    body.optDouble("x", 0.0).toFloat(),
                    body.optDouble("y", 0.0).toFloat(),
                    body.optDouble("dx", 0.0).toFloat(),
                    body.optDouble("dy", 0.0).toFloat(),
                )
                "type" -> svc.typeText(body.optString("text"))
                "key" -> svc.performKey(body.optString("key"))
                "open_app" -> svc.openApp(body.optString("package"))
                else -> {
                    writeJson(out, 400, JSONObject().put("code", "bad_action").put("error", "unsupported action type: $type"))
                    return
                }
            }
            if (ok) {
                writeJson(out, 200, JSONObject().put("ok", true))
            } else {
                writeJson(out, 422, JSONObject().put("code", "action_failed").put("error", "action $type failed"))
            }
            return
        }

        if (method == "GET" && path == "/v1/notifications") {
            val nsvc = FleetNotificationService.instance() ?: run {
                writeJson(out, 503, JSONObject().put("code", "notifications_off").put("error", "enable Notification Access for Fleet Bridge"))
                return
            }
            val limit = query["limit"]?.toIntOrNull() ?: 50
            writeJson(out, 200, JSONObject().put("notifications", nsvc.listNotifications(limit)))
            return
        }

        if (method == "POST" && path == "/v1/notifications/reply") {
            if (BridgeConfig.isPaused(ctx)) {
                writeJson(out, 403, JSONObject().put("code", "paused").put("error", "Bridge is paused by user"))
                return
            }
            val nsvc = FleetNotificationService.instance() ?: run {
                writeJson(out, 503, JSONObject().put("code", "notifications_off").put("error", "enable Notification Access for Fleet Bridge"))
                return
            }
            val body = parseJson(bodyBytes) ?: run {
                writeJson(out, 400, JSONObject().put("code", "bad_json").put("error", "invalid JSON body"))
                return
            }
            val ok = nsvc.reply(body.optString("key"), body.optString("text"))
            writeJson(out, if (ok) 200 else 422, JSONObject().put("ok", ok))
            return
        }

        if (method == "POST" && path == "/v1/notifications/clear") {
            if (BridgeConfig.isPaused(ctx)) {
                writeJson(out, 403, JSONObject().put("code", "paused").put("error", "Bridge is paused by user"))
                return
            }
            val nsvc = FleetNotificationService.instance() ?: run {
                writeJson(out, 503, JSONObject().put("code", "notifications_off").put("error", "enable Notification Access for Fleet Bridge"))
                return
            }
            val body = parseJson(bodyBytes) ?: JSONObject()
            val ok = nsvc.clear(body.optString("key"))
            writeJson(out, if (ok) 200 else 422, JSONObject().put("ok", ok))
            return
        }

        if (path == "/v1/clipboard") {
            if (BridgeConfig.isPaused(ctx)) {
                writeJson(out, 403, JSONObject().put("code", "paused").put("error", "Bridge is paused by user"))
                return
            }
            val svc = FleetAccessibilityService.instance() ?: run {
                writeJson(out, 503, JSONObject().put("code", "accessibility_off").put("error", "enable Fleet Bridge in Accessibility Settings"))
                return
            }
            when (method) {
                "GET" -> writeJson(out, 200, JSONObject().put("text", svc.getClipboard()))
                "POST" -> {
                    val body = parseJson(bodyBytes) ?: run {
                        writeJson(out, 400, JSONObject().put("code", "bad_json").put("error", "invalid JSON body"))
                        return
                    }
                    svc.setClipboard(body.optString("text"))
                    writeJson(out, 200, JSONObject().put("ok", true))
                }
                else -> writeJson(out, 405, JSONObject().put("code", "method_not_allowed").put("error", "use GET or POST"))
            }
            return
        }

        writeJson(out, 404, JSONObject().put("code", "not_found").put("error", "unknown endpoint: $path"))
    }

    private fun screenBounds(): android.graphics.Rect {
        val wm = ctx.getSystemService(Context.WINDOW_SERVICE) as WindowManager
        return wm.maximumWindowMetrics.bounds
    }

    private fun parseJson(bytes: ByteArray): JSONObject? {
        if (bytes.isEmpty()) return JSONObject()
        return try {
            JSONObject(bytes.toString(Charsets.UTF_8))
        } catch (_: Throwable) {
            null
        }
    }

    private fun parseQuery(q: String): Map<String, String> {
        if (q.isEmpty()) return emptyMap()
        val out = LinkedHashMap<String, String>()
        for (pair in q.split('&')) {
            val eq = pair.indexOf('=')
            if (eq > 0) {
                val k = URLDecoder.decode(pair.substring(0, eq), "UTF-8")
                val v = URLDecoder.decode(pair.substring(eq + 1), "UTF-8")
                out[k] = v
            }
        }
        return out
    }

    private fun readHeaderBlock(input: BufferedInputStream): ByteArray? {
        val buf = ByteArrayOutputStream(512)
        var state = 0
        while (buf.size() < 16_384) {
            val b = input.read()
            if (b < 0) return if (buf.size() == 0) null else buf.toByteArray()
            buf.write(b)
            state = when {
                state == 0 && b == '\r'.code -> 1
                state == 1 && b == '\n'.code -> 2
                state == 2 && b == '\r'.code -> 3
                state == 3 && b == '\n'.code -> return buf.toByteArray()
                b == '\r'.code -> 1
                else -> 0
            }
        }
        return null
    }

    private fun readExact(input: BufferedInputStream, len: Int): ByteArray {
        val out = ByteArray(len)
        var off = 0
        while (off < len) {
            val n = input.read(out, off, len - off)
            if (n <= 0) break
            off += n
        }
        return if (off == len) out else out.copyOf(off)
    }

    private fun writeJson(out: OutputStream, status: Int, obj: JSONObject) {
        writeBytes(out, status, "application/json; charset=utf-8", obj.toString().toByteArray(Charsets.UTF_8))
    }

    private fun writeBytes(out: OutputStream, status: Int, contentType: String, payload: ByteArray) {
        val reason = when (status) {
            200 -> "OK"
            400 -> "Bad Request"
            401 -> "Unauthorized"
            403 -> "Forbidden"
            404 -> "Not Found"
            405 -> "Method Not Allowed"
            409 -> "Conflict"
            413 -> "Payload Too Large"
            429 -> "Too Many Requests"
            422 -> "Unprocessable Entity"
            503 -> "Service Unavailable"
            else -> "Internal Server Error"
        }
        val header = "HTTP/1.1 $status $reason\r\n" +
            "Content-Type: $contentType\r\n" +
            "Content-Length: ${payload.size}\r\n" +
            "Connection: close\r\n\r\n"
        out.write(header.toByteArray(Charsets.ISO_8859_1))
        out.write(payload)
        out.flush()
    }
}
