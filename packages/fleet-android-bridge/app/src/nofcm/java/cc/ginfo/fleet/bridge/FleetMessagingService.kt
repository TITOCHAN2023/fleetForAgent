package cc.ginfo.fleet.bridge

import android.app.Service
import android.content.Context
import android.content.Intent
import android.os.IBinder

/**
 * Stand-in for the Firebase-based FleetMessagingService in builds without
 * Firebase (build-apk.sh): no Wake-on-Push, same API for the rest of the app.
 * Gradle builds use src/main's real service.
 */
class FleetMessagingService : Service() {
    override fun onBind(intent: Intent?): IBinder? = null

    companion object {
        fun requestTokenAsync(ctx: Context, onReady: ((String) -> Unit)? = null) {}

        fun fetchTokenSync(ctx: Context): String = BridgeConfig.getPushToken(ctx)
    }
}
