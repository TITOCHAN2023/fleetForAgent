package cc.ginfo.fleet.bridge

import android.content.Context
import android.util.Base64
import java.security.SecureRandom

object BridgeConfig {
    private const val PREFS = "fleet_bridge_prefs"
    private const val KEY_TOKEN = "token"
    private const val KEY_PAUSED = "paused"
    private const val KEY_ALLOW_LOCKED = "allow_locked"
    private const val KEY_BLOCKLIST = "blocklist"
    private const val KEY_PUSH_TOKEN = "fcm_push_token"

    const val DEFAULT_PORT = 17980
    const val AGENT_WAKE_PORT = 17890

    private val DEFAULT_BLOCKLIST = listOf(
        "com.android.vending",
        "com.google.android.gms.auth",
        "com.google.android.apps.walletnfcrel",
        "com.eg.android.AlipayGphone",
        "com.tencent.mm.plugin.wallet",
        "com.agilebits.onepassword",
        "com.x8bit.bitwarden",
        "com.lastpass.lpandroid",
        "keepass2android",
        ".bank",
        ".pay",
        ".wallet",
    )

    private fun prefs(ctx: Context) =
        ctx.applicationContext.getSharedPreferences(PREFS, Context.MODE_PRIVATE)

    @Synchronized
    fun getOrCreateToken(ctx: Context): String {
        val p = prefs(ctx)
        val existing = p.getString(KEY_TOKEN, null)?.trim()
        if (!existing.isNullOrEmpty()) return existing
        val bytes = ByteArray(32)
        SecureRandom().nextBytes(bytes)
        val tok = Base64.encodeToString(bytes, Base64.URL_SAFE or Base64.NO_WRAP or Base64.NO_PADDING)
        p.edit().putString(KEY_TOKEN, tok).apply()
        return tok
    }

    @Synchronized
    fun rotateToken(ctx: Context): String {
        val bytes = ByteArray(32)
        SecureRandom().nextBytes(bytes)
        val tok = Base64.encodeToString(bytes, Base64.URL_SAFE or Base64.NO_WRAP or Base64.NO_PADDING)
        prefs(ctx).edit().putString(KEY_TOKEN, tok).apply()
        return tok
    }

    fun isPaused(ctx: Context): Boolean = prefs(ctx).getBoolean(KEY_PAUSED, false)

    fun setPaused(ctx: Context, paused: Boolean) {
        prefs(ctx).edit().putBoolean(KEY_PAUSED, paused).apply()
    }

    fun allowWhenLocked(ctx: Context): Boolean = prefs(ctx).getBoolean(KEY_ALLOW_LOCKED, false)

    fun setAllowWhenLocked(ctx: Context, allow: Boolean) {
        prefs(ctx).edit().putBoolean(KEY_ALLOW_LOCKED, allow).apply()
    }

    fun blocklist(ctx: Context): List<String> {
        val raw = prefs(ctx).getString(KEY_BLOCKLIST, null) ?: return DEFAULT_BLOCKLIST
        return raw.lineSequence()
            .map { it.trim().lowercase() }
            .filter { it.isNotEmpty() && !it.startsWith("#") }
            .toList()
    }

    fun setBlocklistText(ctx: Context, text: String) {
        prefs(ctx).edit().putString(KEY_BLOCKLIST, text).apply()
    }

    fun blocklistText(ctx: Context): String =
        prefs(ctx).getString(KEY_BLOCKLIST, null) ?: DEFAULT_BLOCKLIST.joinToString("\n")

    fun getPushToken(ctx: Context): String =
        prefs(ctx).getString(KEY_PUSH_TOKEN, null)?.trim().orEmpty()

    fun setPushToken(ctx: Context, token: String) {
        val clean = token.trim()
        if (clean.isNotEmpty()) {
            prefs(ctx).edit().putString(KEY_PUSH_TOKEN, clean).apply()
        }
    }
}
