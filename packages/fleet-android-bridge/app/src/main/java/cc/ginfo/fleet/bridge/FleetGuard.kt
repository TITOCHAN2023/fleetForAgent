package cc.ginfo.fleet.bridge

import android.app.KeyguardManager
import android.content.Context
import java.security.MessageDigest

data class GuardFailure(val status: Int, val code: String, val message: String)

object FleetGuard {
    fun authorize(ctx: Context, authHeader: String?): Boolean {
        val raw = authHeader?.trim() ?: return false
        if (!raw.startsWith("Bearer ", ignoreCase = true)) return false
        val supplied = raw.substring(7).trim().toByteArray(Charsets.UTF_8)
        val expected = BridgeConfig.getOrCreateToken(ctx).toByteArray(Charsets.UTF_8)
        if (supplied.isEmpty() || expected.isEmpty()) return false
        return MessageDigest.isEqual(supplied, expected)
    }

    fun isDeviceLocked(ctx: Context): Boolean {
        val km = ctx.getSystemService(Context.KEYGUARD_SERVICE) as? KeyguardManager ?: return false
        return km.isKeyguardLocked
    }

    fun checkScreenAccess(ctx: Context): GuardFailure? {
        if (BridgeConfig.isPaused(ctx)) {
            return GuardFailure(403, "paused", "Bridge is paused by user")
        }
        if (isDeviceLocked(ctx) && !BridgeConfig.allowWhenLocked(ctx)) {
            return GuardFailure(403, "device_locked", "Device is locked")
        }
        val fg = FleetAccessibilityService.currentPackage()?.lowercase().orEmpty()
        if (fg.isNotEmpty()) {
            val rules = BridgeConfig.blocklist(ctx)
            for (rule in rules) {
                if (fg == rule || fg.contains(rule)) {
                    return GuardFailure(403, "blocked_app", "Foreground app is protected: $fg")
                }
            }
        }
        return null
    }
}
