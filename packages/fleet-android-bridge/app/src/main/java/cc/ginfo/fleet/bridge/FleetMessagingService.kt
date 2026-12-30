package cc.ginfo.fleet.bridge

import android.content.Context
import android.util.Log
import com.google.android.gms.tasks.Tasks
import com.google.firebase.messaging.FirebaseMessaging
import com.google.firebase.messaging.FirebaseMessagingService
import com.google.firebase.messaging.RemoteMessage
import java.net.HttpURLConnection
import java.net.URL
import java.util.concurrent.TimeUnit

class FleetMessagingService : FirebaseMessagingService() {

    override fun onNewToken(token: String) {
        super.onNewToken(token)
        BridgeConfig.setPushToken(this, token)
    }

    override fun onMessageReceived(message: RemoteMessage) {
        super.onMessageReceived(message)
        val type = message.data["type"].orEmpty()
        if (type.isNotEmpty() && type != "fleet_wake") return
        FleetKeepAliveService.ensureRunning(this)
        wakeLocalAgent(this)
    }

    companion object {
        private const val TAG = "FleetBridgeFCM"

        fun requestTokenAsync(ctx: Context, onReady: ((String) -> Unit)? = null) {
            val appCtx = ctx.applicationContext
            try {
                FirebaseMessaging.getInstance().token.addOnCompleteListener { task ->
                    if (task.isSuccessful) {
                        val tok = task.result?.trim().orEmpty()
                        if (tok.isNotEmpty()) {
                            BridgeConfig.setPushToken(appCtx, tok)
                            onReady?.invoke(tok)
                        }
                    }
                }
            } catch (_: Throwable) {
                // Firebase not initialized (e.g., build without google-services.json)
            }
        }

        fun fetchTokenSync(ctx: Context): String {
            val cached = BridgeConfig.getPushToken(ctx)
            if (cached.isNotEmpty()) return cached
            return try {
                val tok = Tasks.await(FirebaseMessaging.getInstance().token, 4, TimeUnit.SECONDS)
                    ?.trim()
                    .orEmpty()
                if (tok.isNotEmpty()) {
                    BridgeConfig.setPushToken(ctx, tok)
                }
                tok
            } catch (_: Throwable) {
                ""
            }
        }

        fun wakeLocalAgent(ctx: Context): Boolean {
            for (attempt in 0 until 2) {
                try {
                    val url = URL("http://127.0.0.1:${BridgeConfig.AGENT_WAKE_PORT}/api/wake")
                    val conn = (url.openConnection() as HttpURLConnection).apply {
                        requestMethod = "POST"
                        connectTimeout = 2500
                        readTimeout = 2500
                        doOutput = true
                        setRequestProperty("Content-Type", "application/json")
                    }
                    // The built-in agent's settings API wants its Bearer token
                    // (sent only when that agent is the one on this port).
                    if (AgentConfig.enabled(ctx)) {
                        conn.setRequestProperty("Authorization", "Bearer " + AgentConfig.settingsToken(ctx))
                    }
                    conn.outputStream.use { it.write("{}".toByteArray(Charsets.UTF_8)) }
                    val code = conn.responseCode
                    conn.disconnect()
                    if (code in 200..299) {
                        return true
                    }
                } catch (t: Throwable) {
                    Log.w(TAG, "wakeLocalAgent attempt ${attempt + 1} failed: ${t.message}")
                    if (attempt == 0) {
                        try {
                            Thread.sleep(300)
                        } catch (_: InterruptedException) {
                            break
                        }
                    }
                }
            }
            return false
        }
    }
}
