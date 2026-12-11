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
import android.widget.Button
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast

class MainActivity : Activity() {

    private lateinit var statusView: TextView
    private lateinit var pauseButton: Button
    private lateinit var blocklistEdit: EditText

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
    }

    private fun copyText(label: String, text: String) {
        val cm = getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
        cm.setPrimaryClip(ClipData.newPlainText(label, text))
    }
}
