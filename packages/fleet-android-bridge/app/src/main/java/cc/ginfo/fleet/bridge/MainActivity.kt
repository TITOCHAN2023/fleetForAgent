package cc.ginfo.fleet.bridge

import android.Manifest
import android.app.Activity
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.provider.Settings
import android.app.AlertDialog
import android.text.InputType
import android.text.method.PasswordTransformationMethod
import android.view.View
import android.view.inputmethod.EditorInfo
import android.widget.Button
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.RadioButton
import android.widget.RadioGroup
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast

class MainActivity : Activity() {

    private lateinit var statusView: TextView
    private lateinit var pauseButton: Button
    private lateinit var blocklistEdit: EditText
    private lateinit var agentStatusView: TextView
    private lateinit var hubEdit: EditText
    private lateinit var tokenEdit: EditText
    private lateinit var nameEdit: EditText
    private lateinit var permitGroup: RadioGroup

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)

        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU &&
            checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
        ) {
            requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), 100)
        }

        BridgeConfig.getOrCreateToken(this)
        FleetKeepAliveService.ensureRunning(this)
        FleetMessagingService.requestTokenAsync(this) {
            runOnUiThread { refreshStatus() }
        }

        val pad = (16 * resources.displayMetrics.density).toInt()
        val root = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(pad, pad, pad, pad)
        }

        statusView = TextView(this).apply { textSize = 15f }
        root.addView(statusView)

        pauseButton = Button(this).apply {
            setOnClickListener {
                BridgeConfig.setPaused(this@MainActivity, !BridgeConfig.isPaused(this@MainActivity))
                FleetKeepAliveService.ensureRunning(this@MainActivity)
                refreshStatus()
            }
        }
        root.addView(pauseButton)
        addAgentSection(root)

        root.addView(
            Button(this).apply {
                text = "1. Open Accessibility Settings"
                setOnClickListener { startActivity(Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS)) }
            },
        )
        root.addView(
            Button(this).apply {
                text = "2. Open Notification Access"
                setOnClickListener { startActivity(Intent(Settings.ACTION_NOTIFICATION_LISTENER_SETTINGS)) }
            },
        )
        root.addView(
            Button(this).apply {
                text = "3. Battery Settings (Set Unrestricted)"
                setOnClickListener {
                    val intent = Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS)
                        .setData(Uri.fromParts("package", packageName, null))
                    startActivity(intent)
                }
            },
        )
        root.addView(
            Button(this).apply {
                text = "Copy Termux Bridge Token Command"
                setOnClickListener {
                    val tok = BridgeConfig.getOrCreateToken(this@MainActivity)
                    val cmd = "mkdir -p ~/.fleet-agent && chmod 700 ~/.fleet-agent && printf '%s\\n' '$tok' > ~/.fleet-agent/bridge.token && chmod 600 ~/.fleet-agent/bridge.token"
                    copyText("fleet-bridge-cmd", cmd)
                    Toast.makeText(this@MainActivity, "Copied Termux setup command", Toast.LENGTH_SHORT).show()
                }
            },
        )
        root.addView(
            Button(this).apply {
                text = "Rotate Bridge Token"
                setOnClickListener {
                    BridgeConfig.rotateToken(this@MainActivity)
                    Toast.makeText(this@MainActivity, "Token rotated — re-copy into Termux", Toast.LENGTH_SHORT).show()
                    refreshStatus()
                }
            },
        )

        root.addView(
            TextView(this).apply {
                text = "\nProtected Apps Blocklist (one package or substring per line):"
                textSize = 13f
            },
        )
        blocklistEdit = EditText(this).apply {
            setText(BridgeConfig.blocklistText(this@MainActivity))
            minLines = 5
            textSize = 13f
        }
        root.addView(blocklistEdit)
        root.addView(
            Button(this).apply {
                text = "Save Blocklist"
                setOnClickListener {
                    BridgeConfig.setBlocklistText(this@MainActivity, blocklistEdit.text.toString())
                    Toast.makeText(this@MainActivity, "Blocklist saved", Toast.LENGTH_SHORT).show()
                }
            },
        )

        setContentView(
            ScrollView(this).apply {
                fitsSystemWindows = true
                addView(root)
            },
        )
    }

    override fun onResume() {
        super.onResume()
        refreshStatus()
    }

    private fun refreshStatus() {
        val paused = BridgeConfig.isPaused(this)
        val accOn = FleetAccessibilityService.instance() != null
        val notifOn = FleetNotificationService.instance() != null
        val srvOn = FleetKeepAliveService.runningFlag
        val fcmReady = BridgeConfig.getPushToken(this).isNotEmpty()
        statusView.text = buildString {
            append("Fleet Bridge (127.0.0.1:${BridgeConfig.DEFAULT_PORT})\n")
            append("• HTTP Server: ${if (srvOn) "RUNNING" else "STOPPED"}\n")
            append("• Accessibility: ${if (accOn) "CONNECTED" else "OFF (enable below)"}\n")
            append("• Notifications: ${if (notifOn) "CONNECTED" else "OFF (optional)"}\n")
            append("• Wake Push (FCM): ${if (fcmReady) "READY (Wake-on-Push)" else "INITIALIZING..."}\n")
            append("• Guard: ${if (paused) "PAUSED (blocked)" else "ACTIVE"}\n")
        }
        pauseButton.text = if (paused) "Resume Remote Control" else "Pause Remote Control (Emergency OFF)"
        refreshAgentStatus()
    }

    /**
     * The built-in Fleet agent: hub address, hub token and device name are
     * all it needs; no Termux. The token is never shown again once saved.
     */
    private fun addAgentSection(root: LinearLayout) {
        root.addView(
            TextView(this).apply {
                text = "\nBuilt-in Fleet agent · 內建 Fleet agent"
                textSize = 17f
            },
        )
        agentStatusView = TextView(this).apply { textSize = 13f }
        root.addView(agentStatusView)
        hubEdit = EditText(this).apply {
            hint = "Hub URL, e.g. https://fleet.example.com"
            inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_VARIATION_URI
            setText(AgentConfig.hub(this@MainActivity))
            isSingleLine = true
        }
        root.addView(hubEdit)
        // Hidden like a password, but not declared as one: for password fields some
        // phones force their own keyboard and refuse to paste.
        tokenEdit = EditText(this).apply {
            isSingleLine = true
            inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS
            imeOptions = EditorInfo.IME_FLAG_NO_PERSONALIZED_LEARNING
            importantForAutofill = View.IMPORTANT_FOR_AUTOFILL_NO
            transformationMethod = PasswordTransformationMethod.getInstance()
        }
        root.addView(tokenEdit)
        root.addView(
            Button(this).apply {
                text = "Paste Token · 貼上 token"
                setOnClickListener { pasteToken() }
            },
        )
        nameEdit = EditText(this).apply {
            hint = "Device name (default: ${Build.MODEL})"
            setText(AgentConfig.name(this@MainActivity))
            isSingleLine = true
        }
        root.addView(nameEdit)
        root.addView(TextView(this).apply { text = "Permit (allow: run without asking; this phone has no prompt to answer):"; textSize = 13f })
        permitGroup = RadioGroup(this).apply { orientation = RadioGroup.HORIZONTAL }
        for ((i, p) in AgentConfig.PERMITS.withIndex()) {
            permitGroup.addView(RadioButton(this).apply { id = 1000 + i; text = p })
        }
        permitGroup.check(1000 + AgentConfig.PERMITS.indexOf(AgentConfig.permit(this)))
        root.addView(permitGroup)

        root.addView(
            Button(this).apply {
                text = "Save & Start Agent"
                setOnClickListener { saveAgent(enable = true) }
            },
        )
        root.addView(
            Button(this).apply {
                text = "Stop Agent"
                setOnClickListener { saveAgent(enable = false) }
            },
        )
        root.addView(
            Button(this).apply {
                text = "Show Agent Log"
                setOnClickListener {
                    val tail = AgentProcess.logTail(this@MainActivity).ifEmpty { "(no log yet)" }
                    AlertDialog.Builder(this@MainActivity)
                        .setTitle("agent.log")
                        .setMessage(tail)
                        .setPositiveButton(android.R.string.ok, null)
                        .show()
                }
            },
        )
    }

    private fun saveAgent(enable: Boolean) {
        val hub = hubEdit.text.toString().trim()
        val token = tokenEdit.text.toString().trim()
        if (enable) {
            if (AgentProcess.binary(this) == null) {
                Toast.makeText(this, "This build has no built-in agent (libfleet.so)", Toast.LENGTH_LONG).show()
                return
            }
            if (hub.isEmpty() || (token.isEmpty() && !AgentConfig.hasToken(this))) {
                Toast.makeText(this, "Enter the hub URL and token", Toast.LENGTH_SHORT).show()
                return
            }
        }
        val permit = AgentConfig.PERMITS.getOrElse(permitGroup.checkedRadioButtonId - 1000) { "allow" }
        AgentConfig.save(this, hub, token, nameEdit.text.toString(), permit, enable)
        tokenEdit.setText("")
        FleetKeepAliveService.restartAgent(this)
        Toast.makeText(this, if (enable) "Agent starting…" else "Agent stopped", Toast.LENGTH_SHORT).show()
        statusView.postDelayed({ refreshStatus() }, 1500)
    }

    private fun refreshAgentStatus() {
        tokenEdit.hint = if (AgentConfig.hasToken(this)) "Hub token (saved; leave blank to keep)" else "Hub token (flt_…)"
        val ctx = applicationContext
        Thread {
            val line = when {
                AgentProcess.binary(ctx) == null -> "• Not in this build (no libfleet.so): use Termux instead"
                !AgentConfig.enabled(ctx) -> "• Stopped"
                !AgentConfig.configured(ctx) -> "• Needs hub URL and token"
                else -> {
                    val st = AgentProcess.api(ctx, "/api/state")
                    when {
                        st != null -> buildString {
                            append("• Hub: ${st.optString("conn")}")
                            st.optString("error").takeIf { it.isNotEmpty() }?.let { append(" ($it)") }
                            append("\n• Version: ${st.optString("agentVer")} · permit ${st.optString("permit")}")
                        }
                        AgentProcess.running() -> "• Starting…"
                        else -> "• Not running${AgentProcess.lastExit.takeIf { it.isNotEmpty() }?.let { " ($it)" }.orEmpty()}"
                    }
                }
            }
            runOnUiThread { agentStatusView.text = line }
        }.start()
    }

    /** Fills in the token from the clipboard, also out of a copied install command. */
    private fun pasteToken() {
        val cm = getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
        val clip = cm.primaryClip?.takeIf { it.itemCount > 0 }?.getItemAt(0)?.coerceToText(this)
        val token = TOKEN.find(clip ?: "")?.value
        if (token == null) {
            Toast.makeText(this, "No Fleet token in the clipboard · 剪貼簿裡沒有 token", Toast.LENGTH_LONG).show()
            return
        }
        tokenEdit.setText(token)
        Toast.makeText(this, "Pasted, ends in …${token.takeLast(4)} · 已貼上", Toast.LENGTH_SHORT).show()
    }

    private fun copyText(label: String, text: String) {
        val cm = getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
        cm.setPrimaryClip(ClipData.newPlainText(label, text))
    }

    private companion object {
        val TOKEN = Regex("""flt_[A-Za-z0-9._-]+""")
    }
}
