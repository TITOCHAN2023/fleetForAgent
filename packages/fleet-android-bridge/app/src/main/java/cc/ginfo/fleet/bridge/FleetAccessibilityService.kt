package cc.ginfo.fleet.bridge

import android.accessibilityservice.AccessibilityService
import android.accessibilityservice.GestureDescription
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.graphics.Bitmap
import android.graphics.Path
import android.graphics.Rect
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.view.Display
import android.view.accessibility.AccessibilityEvent
import android.view.accessibility.AccessibilityNodeInfo
import org.json.JSONArray
import org.json.JSONObject
import java.io.ByteArrayOutputStream
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicReference

class FleetAccessibilityService : AccessibilityService() {

    private val mainHandler = Handler(Looper.getMainLooper())

    override fun onServiceConnected() {
        super.onServiceConnected()
        instanceRef.set(this)
        FleetKeepAliveService.ensureRunning(this)
    }

    override fun onAccessibilityEvent(event: AccessibilityEvent?) {
        val pkg = event?.packageName?.toString()
        if (!pkg.isNullOrBlank()) {
            foregroundPkg.set(pkg)
        }
    }

    override fun onInterrupt() {}

    override fun onDestroy() {
        instanceRef.compareAndSet(this, null)
        super.onDestroy()
    }

    fun captureScreenBytes(maxWidth: Int, jpegQuality: Int, format: String): Result<Pair<String, ByteArray>> {
        val latch = CountDownLatch(1)
        val out = AtomicReference<Result<Pair<String, ByteArray>>>()

        takeScreenshot(
            Display.DEFAULT_DISPLAY,
            mainExecutor,
            object : TakeScreenshotCallback {
                override fun onSuccess(screenshot: ScreenshotResult) {
                    val hwBuf = screenshot.hardwareBuffer
                    var hwBmp: Bitmap? = null
                    var softBmp: Bitmap? = null
                    var scaledBmp: Bitmap? = null
                    try {
                        hwBmp = Bitmap.wrapHardwareBuffer(hwBuf, screenshot.colorSpace)
                        if (hwBmp == null) {
                            out.set(Result.failure(IllegalStateException("wrapHardwareBuffer returned null")))
                            return
                        }
                        softBmp = hwBmp.copy(Bitmap.Config.ARGB_8888, false)
                        val target = if (maxWidth in 120 until softBmp.width) {
                            val h = (softBmp.height.toLong() * maxWidth / softBmp.width).toInt().coerceAtLeast(1)
                            scaledBmp = Bitmap.createScaledBitmap(softBmp, maxWidth, h, true)
                            scaledBmp
                        } else {
                            softBmp
                        }
                        val bos = ByteArrayOutputStream()
                        val useJpeg = format.equals("jpeg", true) || format.equals("jpg", true)
                        if (useJpeg) {
                            val q = jpegQuality.coerceIn(30, 95)
                            target.compress(Bitmap.CompressFormat.JPEG, q, bos)
                            out.set(Result.success("image/jpeg" to bos.toByteArray()))
                        } else {
                            target.compress(Bitmap.CompressFormat.PNG, 100, bos)
                            out.set(Result.success("image/png" to bos.toByteArray()))
                        }
                    } catch (t: Throwable) {
                        out.set(Result.failure(t))
                    } finally {
                        scaledBmp?.recycle()
                        softBmp?.recycle()
                        hwBmp?.recycle()
                        hwBuf.close()
                        latch.countDown()
                    }
                }

                override fun onFailure(errorCode: Int) {
                    val reason = when (errorCode) {
                        ERROR_TAKE_SCREENSHOT_INTERVAL_TIME_SHORT -> "screenshot rate-limited"
                        ERROR_TAKE_SCREENSHOT_NO_ACCESSIBILITY_ACCESS -> "no accessibility permission"
                        ERROR_TAKE_SCREENSHOT_SECURE_WINDOW -> "blocked by FLAG_SECURE window"
                        else -> "screenshot failed (code=$errorCode)"
                    }
                    out.set(Result.failure(IllegalStateException(reason)))
                    latch.countDown()
                }
            },
        )

        if (!latch.await(5, TimeUnit.SECONDS)) {
            return Result.failure(IllegalStateException("screenshot timed out"))
        }
        return out.get() ?: Result.failure(IllegalStateException("screenshot empty"))
    }

    fun dumpUiTree(maxNodes: Int = 180): JSONObject {
        val root = rootInActiveWindow
        val arr = JSONArray()
        val rect = Rect()
        val dm = resources.displayMetrics
        val sw = dm.widthPixels
        val sh = dm.heightPixels

        fun walk(node: AccessibilityNodeInfo?, depth: Int) {
            if (node == null || depth > 24 || arr.length() >= maxNodes) return
            node.getBoundsInScreen(rect)
            val visible = node.isVisibleToUser && rect.width() > 0 && rect.height() > 0 &&
                rect.right > 0 && rect.bottom > 0 && rect.left < sw && rect.top < sh
            val text = node.text?.toString()?.trim().orEmpty()
            val desc = node.contentDescription?.toString()?.trim().orEmpty()
            val interesting = visible && (
                text.isNotEmpty() || desc.isNotEmpty() ||
                    node.isClickable || node.isEditable || node.isCheckable || node.isScrollable
                )
            if (interesting) {
                val obj = JSONObject()
                val cls = node.className?.toString()?.substringAfterLast('.').orEmpty()
                val viewId = node.viewIdResourceName?.substringAfterLast('/').orEmpty()
                if (cls.isNotEmpty()) obj.put("cls", cls)
                if (viewId.isNotEmpty()) obj.put("id", viewId)
                if (text.isNotEmpty()) obj.put("text", text.take(160))
                if (desc.isNotEmpty() && desc != text) obj.put("desc", desc.take(160))
                obj.put("cx", (rect.left + rect.right) / 2)
                obj.put("cy", (rect.top + rect.bottom) / 2)
                obj.put("bounds", JSONArray(listOf(rect.left, rect.top, rect.right, rect.bottom)))
                if (node.isClickable) obj.put("click", true)
                if (node.isEditable) obj.put("edit", true)
                if (node.isFocused) obj.put("focus", true)
                if (node.isChecked) obj.put("checked", true)
                arr.put(obj)
            }
            for (i in 0 until node.childCount) {
                if (arr.length() >= maxNodes) break
                val child = node.getChild(i)
                walk(child, depth + 1)
                child?.recycle()
            }
        }

        try {
            walk(root, 0)
        } finally {
            root?.recycle()
        }
        return JSONObject()
            .put("package", foregroundPkg.get().orEmpty())
            .put("width", sw)
            .put("height", sh)
            .put("nodes", arr)
    }

    fun tap(x: Float, y: Float, count: Int = 1): Boolean {
        val repeats = count.coerceIn(1, 3)
        for (i in 0 until repeats) {
            val path = Path().apply { moveTo(x, y) }
            if (!runStroke(path, 60L)) return false
            if (i + 1 < repeats) Thread.sleep(70)
        }
        return true
    }

    fun longPress(x: Float, y: Float, durationMs: Long = 650L): Boolean {
        val path = Path().apply { moveTo(x, y) }
        return runStroke(path, durationMs.coerceIn(300L, 3000L))
    }

    fun swipe(x1: Float, y1: Float, x2: Float, y2: Float, durationMs: Long = 300L): Boolean {
        val path = Path().apply {
            moveTo(x1, y1)
            lineTo(x2, y2)
        }
        return runStroke(path, durationMs.coerceIn(50L, 2500L))
    }

    fun scroll(x: Float, y: Float, dx: Float, dy: Float): Boolean {
        // Positive dy scrolls down (finger moves up).
        val dm = resources.displayMetrics
        val sx = if (x > 0f) x else dm.widthPixels / 2f
        val sy = if (y > 0f) y else dm.heightPixels / 2f
        val scale = if (kotlin.math.abs(dy) <= 15f && kotlin.math.abs(dx) <= 15f) 120f else 1f
        val ex = (sx - dx * scale).coerceIn(20f, (dm.widthPixels - 20).toFloat())
        val ey = (sy - dy * scale).coerceIn(20f, (dm.heightPixels - 20).toFloat())
        return swipe(sx, sy, ex, ey, 260L)
    }

    fun typeText(text: String): Boolean {
        val root = rootInActiveWindow ?: return false
        var target: AccessibilityNodeInfo? = null
        try {
            target = root.findFocus(AccessibilityNodeInfo.FOCUS_INPUT) ?: findFirstEditable(root)
            if (target != null) {
                val args = Bundle().apply {
                    putCharSequence(AccessibilityNodeInfo.ACTION_ARGUMENT_SET_TEXT_CHARSEQUENCE, text)
                }
                if (target.performAction(AccessibilityNodeInfo.ACTION_SET_TEXT, args)) {
                    return true
                }
                // Fallback: copy to clipboard and paste into focused field.
                setClipboard(text)
                if (target.performAction(AccessibilityNodeInfo.ACTION_PASTE)) {
                    return true
                }
            }
            return false
        } finally {
            target?.recycle()
            root.recycle()
        }
    }

    fun performKey(spec: String): Boolean {
        return when (spec.trim().lowercase()) {
            "home", "super" -> performGlobalAction(GLOBAL_ACTION_HOME)
            "back", "escape", "esc" -> performGlobalAction(GLOBAL_ACTION_BACK)
            "recents", "overview", "app_switch" -> performGlobalAction(GLOBAL_ACTION_RECENTS)
            "notifications" -> performGlobalAction(GLOBAL_ACTION_NOTIFICATIONS)
            "quick_settings" -> performGlobalAction(GLOBAL_ACTION_QUICK_SETTINGS)
            "power_dialog" -> performGlobalAction(GLOBAL_ACTION_POWER_DIALOG)
            "lock" -> performGlobalAction(GLOBAL_ACTION_LOCK_SCREEN)
            "enter", "return" -> {
                val root = rootInActiveWindow ?: return false
                val target = root.findFocus(AccessibilityNodeInfo.FOCUS_INPUT)
                try {
                    target?.performAction(AccessibilityNodeInfo.AccessibilityAction.ACTION_IME_ENTER.id) ?: false
                } finally {
                    target?.recycle()
                    root.recycle()
                }
            }
            else -> false
        }
    }

    fun openApp(packageName: String): Boolean {
        val launch = packageManager.getLaunchIntentForPackage(packageName.trim()) ?: return false
        launch.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        startActivity(launch)
        return true
    }

    fun getClipboard(): String {
        val latch = CountDownLatch(1)
        val out = AtomicReference("")
        mainHandler.post {
            try {
                val cm = getSystemService(Context.CLIPBOARD_SERVICE) as? ClipboardManager
                val clip = cm?.primaryClip
                if (clip != null && clip.itemCount > 0) {
                    out.set(clip.getItemAt(0).coerceToText(this)?.toString().orEmpty())
                }
            } finally {
                latch.countDown()
            }
        }
        latch.await(2, TimeUnit.SECONDS)
        return out.get()
    }

    fun setClipboard(text: String) {
        val latch = CountDownLatch(1)
        mainHandler.post {
            try {
                val cm = getSystemService(Context.CLIPBOARD_SERVICE) as? ClipboardManager
                cm?.setPrimaryClip(ClipData.newPlainText("fleet", text))
            } finally {
                latch.countDown()
            }
        }
        latch.await(2, TimeUnit.SECONDS)
    }

    private fun findFirstEditable(node: AccessibilityNodeInfo?, depth: Int = 0): AccessibilityNodeInfo? {
        if (node == null || depth > 20) return null
        if (node.isEditable && node.isVisibleToUser) return AccessibilityNodeInfo.obtain(node)
        for (i in 0 until node.childCount) {
            val child = node.getChild(i)
            val found = findFirstEditable(child, depth + 1)
            child?.recycle()
            if (found != null) return found
        }
        return null
    }

    private fun runStroke(path: Path, durationMs: Long): Boolean {
        val stroke = GestureDescription.StrokeDescription(path, 0L, durationMs)
        val gesture = GestureDescription.Builder().addStroke(stroke).build()
        val latch = CountDownLatch(1)
        val ok = AtomicReference(false)
        mainHandler.post {
            val dispatched = dispatchGesture(
                gesture,
                object : GestureResultCallback() {
                    override fun onCompleted(gestureDescription: GestureDescription?) {
                        ok.set(true)
                        latch.countDown()
                    }

                    override fun onCancelled(gestureDescription: GestureDescription?) {
                        ok.set(false)
                        latch.countDown()
                    }
                },
                null,
            )
            if (!dispatched) {
                ok.set(false)
                latch.countDown()
            }
        }
        latch.await(durationMs + 2500L, TimeUnit.MILLISECONDS)
        return ok.get()
    }

    companion object {
        private val instanceRef = AtomicReference<FleetAccessibilityService?>(null)
        private val foregroundPkg = AtomicReference<String?>(null)

        fun instance(): FleetAccessibilityService? = instanceRef.get()
        fun currentPackage(): String? = foregroundPkg.get()
    }
}
