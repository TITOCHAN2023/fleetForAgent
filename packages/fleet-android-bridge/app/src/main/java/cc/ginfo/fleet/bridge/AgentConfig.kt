package cc.ginfo.fleet.bridge

import android.content.Context
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.Base64
import java.security.KeyStore
import java.security.SecureRandom
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

/**
 * Settings of the built-in Fleet agent (the Go binary shipped as libfleet.so).
 * The hub token is sealed with an Android Keystore key, so a copy of the
 * prefs file alone does not reveal it.
 */
object AgentConfig {
    private const val PREFS = "fleet_agent_prefs"
    private const val KEY_HUB = "hub"
    private const val KEY_TOKEN_SEALED = "token_sealed"
    private const val KEY_NAME = "name"
    private const val KEY_PERMIT = "permit"
    private const val KEY_ENABLED = "enabled"
    private const val KEY_SETTINGS_TOKEN = "settings_token"

    val PERMITS = listOf("allow", "ask", "off")

    private fun prefs(ctx: Context) =
        ctx.applicationContext.getSharedPreferences(PREFS, Context.MODE_PRIVATE)

    fun hub(ctx: Context): String = prefs(ctx).getString(KEY_HUB, null)?.trim().orEmpty()

    fun name(ctx: Context): String = prefs(ctx).getString(KEY_NAME, null)?.trim().orEmpty()

    /** "allow" by default: a phone has no screen to answer an "ask" prompt on. */
    fun permit(ctx: Context): String =
        prefs(ctx).getString(KEY_PERMIT, null)?.takeIf { it in PERMITS } ?: "allow"

    fun enabled(ctx: Context): Boolean = prefs(ctx).getBoolean(KEY_ENABLED, false)

    fun hasToken(ctx: Context): Boolean = !prefs(ctx).getString(KEY_TOKEN_SEALED, null).isNullOrEmpty()

    /** The hub token, or "" when none is saved or the Keystore key is gone. */
    fun token(ctx: Context): String =
        prefs(ctx).getString(KEY_TOKEN_SEALED, null)?.let { SecretBox.open(it) }.orEmpty()

    fun configured(ctx: Context): Boolean = hub(ctx).isNotEmpty() && token(ctx).isNotEmpty()

    /**
     * Saves the settings. A blank [token] keeps the saved one, so the form
     * never has to show it again.
     */
    fun save(ctx: Context, hub: String, token: String, name: String, permit: String, enabled: Boolean) {
        val e = prefs(ctx).edit()
            .putString(KEY_HUB, hub.trim())
            .putString(KEY_NAME, name.trim())
            .putString(KEY_PERMIT, permit.takeIf { it in PERMITS } ?: "allow")
            .putBoolean(KEY_ENABLED, enabled)
        if (token.isNotBlank()) e.putString(KEY_TOKEN_SEALED, SecretBox.seal(token.trim()))
        e.apply()
    }

    fun setEnabled(ctx: Context, enabled: Boolean) {
        prefs(ctx).edit().putBoolean(KEY_ENABLED, enabled).apply()
    }

    /** Bearer token for the agent's loopback settings API (127.0.0.1:17890). */
    @Synchronized
    fun settingsToken(ctx: Context): String {
        val p = prefs(ctx)
        p.getString(KEY_SETTINGS_TOKEN, null)?.takeIf { it.isNotEmpty() }?.let { return it }
        val bytes = ByteArray(32).also { SecureRandom().nextBytes(it) }
        val tok = Base64.encodeToString(bytes, Base64.URL_SAFE or Base64.NO_WRAP or Base64.NO_PADDING)
        p.edit().putString(KEY_SETTINGS_TOKEN, tok).apply()
        return tok
    }
}

/** AES-GCM with a non-exportable Android Keystore key. */
private object SecretBox {
    private const val ALIAS = "fleet_agent_secret"
    private const val TRANSFORM = "AES/GCM/NoPadding"

    private fun key(): SecretKey {
        val ks = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        (ks.getEntry(ALIAS, null) as? KeyStore.SecretKeyEntry)?.let { return it.secretKey }
        val gen = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore")
        gen.init(
            KeyGenParameterSpec.Builder(ALIAS, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT)
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .setKeySize(256)
                .build(),
        )
        return gen.generateKey()
    }

    fun seal(plain: String): String {
        val c = Cipher.getInstance(TRANSFORM)
        c.init(Cipher.ENCRYPT_MODE, key())
        val ct = c.doFinal(plain.toByteArray(Charsets.UTF_8))
        return b64(c.iv) + ":" + b64(ct)
    }

    fun open(sealed: String): String? = try {
        val (iv, ct) = sealed.split(":", limit = 2).map { Base64.decode(it, Base64.NO_WRAP) }
        val c = Cipher.getInstance(TRANSFORM)
        c.init(Cipher.DECRYPT_MODE, key(), GCMParameterSpec(128, iv))
        String(c.doFinal(ct), Charsets.UTF_8)
    } catch (_: Exception) {
        null
    }

    private fun b64(b: ByteArray) = Base64.encodeToString(b, Base64.NO_WRAP)
}
