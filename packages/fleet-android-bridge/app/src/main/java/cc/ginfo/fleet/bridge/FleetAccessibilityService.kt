package cc.ginfo.fleet.bridge

import android.accessibilityservice.AccessibilityService
import android.accessibilityservice.GestureDescription
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.graphics.Bitmap
import android.graphics.Color
import android.graphics.Path
import android.graphics.PixelFormat
import android.graphics.Rect
import android.graphics.drawable.GradientDrawable
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import android.util.Log
import android.view.Display
import android.view.Gravity
import android.view.View
import android.view.WindowManager
import android.view.accessibility.AccessibilityEvent
import android.view.accessibility.AccessibilityNodeInfo
import android.widget.Button
import android.widget.LinearLayout
import android.widget.TextView
import org.json.JSONArray
import org.json.JSONObject
import java.io.ByteArrayOutputStream
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicLong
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
        if (event != null && pkg != packageName) {
            // Our own overlays do not count as the screen changing.
            lastUiEventAt.set(SystemClock.uptimeMillis())
            if (event.eventType == AccessibilityEvent.TYPE_WINDOW_STATE_CHANGED) {
                windowStateSeq.incrementAndGet()
            }
        }
    }

    /**
     * Blocks until no UI event arrived for [quietMs], or [timeoutMs] passes.
     * This replaces screenshot polling: takeScreenshot allows ~3 frames/s.
     *
     * The quiet time counts from this call at the earliest: right after a tap
     * the app has not reacted yet, and the last event is old. A caller that
     * gives no time to wait ([timeoutMs] < [quietMs]) just gets the state now.
     */
    fun waitIdle(quietMs: Long, timeoutMs: Long): JSONObject {
        val start = SystemClock.uptimeMillis()
        val deadline = start + timeoutMs
        val notBefore = if (timeoutMs >= quietMs) start else 0L
        while (true) {
            val now = SystemClock.uptimeMillis()
            if (now - maxOf(lastUiEventAt.get(), notBefore) >= quietMs) {
                return JSONObject().put("idle", true).put("waited_ms", now - start)
            }
            if (now >= deadline) {
                return JSONObject().put("idle", false).put("waited_ms", now - start)
            }
            Thread.sleep(30)
        }
    }

    /**
     * Shows a marker at (x, y) and a countdown bar with a Cancel button, then
     * taps (x, y) unless the person pressed Cancel or switched/left the app.
     * If the countdown cannot be shown, nobody could cancel: it does not tap.
     * Runs on a request thread; views are touched only on the main thread.
     */
    fun confirmTap(x: Float, y: Float, durationMs: Long): JSONObject {
        val window = durationMs.coerceIn(500L, 15_000L)
        val cancelled = AtomicBoolean(false)
        val startSeq = windowStateSeq.get()
        val wm = getSystemService(WINDOW_SERVICE) as WindowManager
        val views = ArrayList<View>()
        val dm = resources.displayMetrics
        val shown = CountDownLatch(1)
        val visible = AtomicBoolean(false)
        var label: TextView? = null
        mainHandler.post {
            try {
                val overlayFlags = WindowManager.LayoutParams.FLAG_NOT_FOCUSABLE or
                    WindowManager.LayoutParams.FLAG_LAYOUT_IN_SCREEN or
                    WindowManager.LayoutParams.FLAG_LAYOUT_NO_LIMITS
                val ring = (48 * dm.density).toInt()
                val marker = View(this).apply {
                    background = GradientDrawable().apply {
                        shape = GradientDrawable.OVAL
                        setStroke((4 * dm.density).toInt(), Color.rgb(255, 59, 48))
                        setColor(Color.argb(40, 255, 59, 48))
                    }
                }
                wm.addView(marker, WindowManager.LayoutParams(
                    ring, ring, WindowManager.LayoutParams.TYPE_ACCESSIBILITY_OVERLAY,
                    overlayFlags or WindowManager.LayoutParams.FLAG_NOT_TOUCHABLE, PixelFormat.TRANSLUCENT,
                ).apply {
                    gravity = Gravity.TOP or Gravity.START
                    this.x = x.toInt() - ring / 2
                    this.y = y.toInt() - ring / 2
                })
                views.add(marker)

                val pad = (12 * dm.density).toInt()
                val text = TextView(this).apply {
                    setTextColor(Color.WHITE)
                    textSize = 16f
                }
                label = text
                val cancel = Button(this).apply {
                    setText(R.string.confirm_cancel)
                    setOnClickListener { cancelled.set(true) }
                }
                val bar = LinearLayout(this).apply {
                    orientation = LinearLayout.HORIZONTAL
                    gravity = Gravity.CENTER_VERTICAL
                    setPadding(pad, pad, pad, pad)
                    setBackgroundColor(Color.argb(230, 30, 30, 30))
                    addView(text, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f))
                    addView(cancel)
                }
                // Keep the bar away from the target so it never covers it.
                val atTop = y > dm.heightPixels / 2f
                wm.addView(bar, WindowManager.LayoutParams(
                    WindowManager.LayoutParams.MATCH_PARENT, WindowManager.LayoutParams.WRAP_CONTENT,
                    WindowManager.LayoutParams.TYPE_ACCESSIBILITY_OVERLAY, overlayFlags, PixelFormat.TRANSLUCENT,
                ).apply { gravity = if (atTop) Gravity.TOP else Gravity.BOTTOM })
                views.add(bar)
                visible.set(true)
            } catch (t: Throwable) {
                Log.w("FleetBridge", "confirm overlay failed", t)
            } finally {
                shown.countDown()
            }
        }
        shown.await(2, TimeUnit.SECONDS)

        val start = SystemClock.uptimeMillis()
        var reason = ""
        while (true) {
            val left = window - (SystemClock.uptimeMillis() - start)
            if (!visible.get()) { reason = "overlay_failed"; break }
            if (cancelled.get()) { reason = "cancelled"; break }
            if (windowStateSeq.get() != startSeq) { reason = "screen_changed"; break }
            if (left <= 0) break
            val secs = String.format("%.1f", left / 1000.0)
            mainHandler.post { label?.text = getString(R.string.confirm_countdown, secs) }
            Thread.sleep(100)
        }
        val removed = CountDownLatch(1)
        mainHandler.post {
            for (v in views) {
                try { wm.removeView(v) } catch (_: Throwable) {}
            }
            removed.countDown()
        }
        removed.await(2, TimeUnit.SECONDS)
        if (reason == "overlay_failed") {
            return JSONObject().put("code", "confirm_unavailable")
                .put("error", "could not show the confirm countdown on the phone; nothing was tapped")
        }
        if (reason.isNotEmpty()) {
            return JSONObject().put("confirmed", false).put("reason", reason)
        }
        Thread.sleep(60) // let the overlay leave before the gesture lands
        val ok = tap(x, y, 1)
        return JSONObject().put("confirmed", ok).put("reason", if (ok) "" else "tap_failed")
    }

    /**
     * Clicks the visible element whose text / content description / view id
     * contains the query (case-insensitive; exact text matches win).
     * [index] is 1-based; 0 means the match must be unique.
     */
    fun tapElement(text: String, desc: String, id: String, index: Int): JSONObject {
        val root = rootInActiveWindow ?: return JSONObject().put("code", "no_window").put("error", "no active window")
        val matches = ArrayList<AccessibilityNodeInfo>()
        val q = text.trim().lowercase()
        val qd = desc.trim().lowercase()
        val qi = id.trim().lowercase()
        fun label(n: AccessibilityNodeInfo) =
            n.text?.toString()?.trim().orEmpty().ifEmpty { n.contentDescription?.toString()?.trim().orEmpty() }
        fun walk(node: AccessibilityNodeInfo?, depth: Int) {
            if (node == null || depth > 24) return
            if (node.isVisibleToUser) {
                val t = node.text?.toString()?.lowercase().orEmpty()
                val d = node.contentDescription?.toString()?.lowercase().orEmpty()
                val v = node.viewIdResourceName?.lowercase().orEmpty()
                val hit = (q.isEmpty() || t.contains(q) || d.contains(q)) &&
                    (qd.isEmpty() || d.contains(qd)) &&
                    (qi.isEmpty() || v.substringAfterLast('/') == qi || v.contains(qi))
                if (hit) matches.add(AccessibilityNodeInfo.obtain(node))
            }
            for (i in 0 until node.childCount) {
                val child = node.getChild(i)
                walk(child, depth + 1)
                child?.recycle()
            }
        }
        try {
            walk(root, 0)
            val exact = if (q.isEmpty()) matches else matches.filter {
                it.text?.toString()?.trim()?.lowercase() == q || it.contentDescription?.toString()?.trim()?.lowercase() == q
            }
            val pool = exact.ifEmpty { matches }
            val candidates = JSONArray(pool.take(20).map { label(it) })
            if (pool.isEmpty()) {
                return JSONObject().put("code", "element_not_found")
                    .put("error", "no visible element matches; call ui to list them")
            }
            if (index == 0 && pool.size > 1) {
                return JSONObject().put("code", "ambiguous_element")
                    .put("error", "${pool.size} elements match ${candidates}; pass index (1-based) or a longer text")
                    .put("candidates", candidates)
            }
            val pick = pool.getOrNull(if (index == 0) 0 else index - 1)
                ?: return JSONObject().put("code", "element_not_found").put("error", "index $index out of ${pool.size} matches")
            return clickNode(pick, label(pick))
        } finally {
            for (m in matches) m.recycle()
            root.recycle()
        }
    }

    /**
     * Clicks [pick] through accessibility (the node or its nearest clickable
     * ancestor), falling back to a tap on its centre.
     */
    private fun clickNode(pick: AccessibilityNodeInfo, label: String): JSONObject {
        val rect = Rect().also { pick.getBoundsInScreen(it) }
        var node: AccessibilityNodeInfo? = AccessibilityNodeInfo.obtain(pick)
        var clicked = false
        while (node != null && !clicked) {
            if (node.isClickable) clicked = node.performAction(AccessibilityNodeInfo.ACTION_CLICK)
            val parent = if (clicked) null else node.parent
            node.recycle()
            node = parent
        }
        val method = if (clicked) "click" else "gesture"
        if (!clicked && !tap(rect.exactCenterX(), rect.exactCenterY(), 1)) {
            return JSONObject().put("code", "action_failed").put("error", "could not click $label")
        }
        return JSONObject().put("ok", true).put("text", label).put("method", method)
            .put("bounds", JSONArray(listOf(rect.left, rect.top, rect.right, rect.bottom)))
    }

    /**
     * What [dumpUiTree] remembers about a listed element, to check it again
     * right before [tapRef] acts on it. An editable field's text is its value,
     * not its name, so typing into it does not make it stale.
     */
    private class UiSnap(
        val path: IntArray,
        val pkg: String,
        val cls: String,
        val viewId: String,
        val name: String,
        val bounds: Rect,
    )

    private class UiListing(val gen: Long, val snaps: List<UiSnap>)

    private val uiGen = AtomicLong(0)
    private val uiListing = AtomicReference(UiListing(0, emptyList()))

    private fun snapName(node: AccessibilityNodeInfo): String {
        val desc = node.contentDescription?.toString()?.trim().orEmpty()
        if (node.isEditable) return desc + "\u0000" + node.hintText?.toString()?.trim().orEmpty()
        return node.text?.toString()?.trim().orEmpty() + "\u0000" + desc
    }

    /**
     * Clicks the element listed as [ref] ("u<gen>.<n>") by the last ui call,
     * after checking it is still that element: same window, path, class, id,
     * name and bounds. Anything else is stale_target, never a guess.
     */
    fun tapRef(ref: String): JSONObject {
        fun stale(why: String) = JSONObject().put("code", "stale_target")
            .put("error", "element $ref changed ($why); call ui again and use the new ref")
        val m = Regex("""^u(\d+)\.(\d+)$""").matchEntire(ref.trim())
            ?: return JSONObject().put("code", "bad_request").put("error", "ref looks like u3.12 (from ui)")
        val gen = m.groupValues[1].toLongOrNull() ?: -1
        val n = m.groupValues[2].toIntOrNull() ?: 0
        val listing = uiListing.get()
        if (gen != listing.gen) return stale("a newer ui listing replaced it")
        val snap = listing.snaps.getOrNull(n - 1)
            ?: return JSONObject().put("code", "element_not_found").put("error", "no element $ref in the last ui listing")
        val root = rootInActiveWindow ?: return stale("no active window")
        if (root.packageName?.toString().orEmpty() != snap.pkg) {
            root.recycle()
            return stale("another app is in front")
        }
        var node: AccessibilityNodeInfo = root
        for (i in snap.path) {
            val child = if (i < node.childCount) node.getChild(i) else null
            node.recycle()
            node = child ?: return stale("element gone")
        }
        try {
            val rect = Rect().also { node.getBoundsInScreen(it) }
            val why = when {
                !node.isVisibleToUser -> "no longer visible"
                node.className?.toString().orEmpty() != snap.cls -> "another kind of element"
                node.viewIdResourceName.orEmpty() != snap.viewId -> "id changed"
                snapName(node) != snap.name -> "label changed"
                listOf(rect.left - snap.bounds.left, rect.top - snap.bounds.top, rect.right - snap.bounds.right, rect.bottom - snap.bounds.bottom)
                    .any { kotlin.math.abs(it) > 2 } -> "moved (scrolled or relaid out)"
                else -> null
            }
            if (why != null) return stale(why)
            val label = node.text?.toString()?.trim().orEmpty().ifEmpty { node.contentDescription?.toString()?.trim().orEmpty() }
            return clickNode(node, label).put("ref", ref)
        } finally {
            node.recycle()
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

        val gen = uiGen.incrementAndGet()
        val snaps = ArrayList<UiSnap>()
        val pkg = root?.packageName?.toString().orEmpty()
        val path = ArrayList<Int>()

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
                snaps.add(
                    UiSnap(path.toIntArray(), pkg, node.className?.toString().orEmpty(), node.viewIdResourceName.orEmpty(), snapName(node), Rect(rect)),
                )
                obj.put("ref", "u$gen.${snaps.size}")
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
                path.add(i)
                walk(child, depth + 1)
                path.removeAt(path.size - 1)
                child?.recycle()
            }
        }

        try {
            walk(root, 0)
        } finally {
            root?.recycle()
        }
        // A slower, older listing must not replace a newer one.
        uiListing.getAndUpdate { if (it.gen > gen) it else UiListing(gen, snaps) }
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
        private val lastUiEventAt = AtomicLong(0L)
        private val windowStateSeq = AtomicLong(0L)

        fun instance(): FleetAccessibilityService? = instanceRef.get()
        fun currentPackage(): String? = foregroundPkg.get()
    }
}
