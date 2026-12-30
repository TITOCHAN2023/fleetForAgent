package cc.ginfo.fleet.bridge

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.os.Build
import android.os.IBinder

class FleetKeepAliveService : Service() {

    private var server: BridgeHttpServer? = null

    override fun onCreate() {
        super.onCreate()
        ensureChannel()
        val srv = BridgeHttpServer(this, BridgeConfig.DEFAULT_PORT)
        try {
            srv.start()
            server = srv
            runningFlag = true
        } catch (_: Throwable) {
            runningFlag = false
        }
        startForegroundCompat(buildNotification())
        SystemDnsSync.start(this)
        syncAgent()
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        when (intent?.action) {
            ACTION_TOGGLE_PAUSE -> {
                BridgeConfig.setPaused(this, !BridgeConfig.isPaused(this))
                updateNotification()
            }
            ACTION_REFRESH -> updateNotification()
            ACTION_AGENT_RESTART -> {
                Thread({ AgentProcess.restart(this); updateNotification() }, "fleet-agent-restart").start()
                return START_STICKY
            }
        }
        if (server == null || server?.isRunning() != true) {
            val srv = BridgeHttpServer(this, BridgeConfig.DEFAULT_PORT)
            try {
                srv.start()
                server = srv
                runningFlag = true
            } catch (_: Throwable) {
                runningFlag = false
            }
        }
        syncAgent()
        return START_STICKY
    }

    override fun onDestroy() {
        SystemDnsSync.stop(this)
        // stop() waits for the agent to exit: keep that off the main thread.
        Thread({ AgentProcess.stop() }, "fleet-agent-stop").start()
        server?.stop()
        server = null
        runningFlag = false
        super.onDestroy()
    }

    override fun onBind(intent: Intent?): IBinder? = null

    /** Starts or stops the built-in agent; stopping blocks, so not on main. */
    private fun syncAgent() {
        Thread({ AgentProcess.sync(this) }, "fleet-agent-sync").start()
    }

    private fun startForegroundCompat(notification: Notification) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
            startForeground(NOTIF_ID, notification, ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE)
        } else {
            startForeground(NOTIF_ID, notification)
        }
    }

    private fun ensureChannel() {
        val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        val ch = NotificationChannel(CHANNEL_ID, "Fleet Bridge", NotificationManager.IMPORTANCE_LOW)
        ch.description = "Loopback HTTP bridge status and quick pause control"
        nm.createNotificationChannel(ch)
    }

    private fun updateNotification() {
        val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        nm.notify(NOTIF_ID, buildNotification())
    }

    private fun buildNotification(): Notification {
        val paused = BridgeConfig.isPaused(this)
        val openIntent = PendingIntent.getActivity(
            this,
            0,
            Intent(this, MainActivity::class.java),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
        )
        val toggleIntent = PendingIntent.getService(
            this,
            1,
            Intent(this, FleetKeepAliveService::class.java).setAction(ACTION_TOGGLE_PAUSE),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
        )
        val title = if (paused) "Fleet Bridge (PAUSED)" else "Fleet Bridge (127.0.0.1:${BridgeConfig.DEFAULT_PORT})"
        val agentOn = AgentConfig.enabled(this) && AgentConfig.configured(this)
        val text = when {
            paused -> "Remote control blocked. Tap Resume to allow."
            agentOn -> "Built-in Fleet agent on · ${AgentConfig.hub(this).removePrefix("https://")}"
            else -> "Ready for a local fleet agent."
        }
        val btnLabel = if (paused) "Resume" else "Pause (OFF)"

        return Notification.Builder(this, CHANNEL_ID)
            .setSmallIcon(android.R.drawable.stat_sys_data_bluetooth)
            .setContentTitle(title)
            .setContentText(text)
            .setOngoing(true)
            .setContentIntent(openIntent)
            .addAction(Notification.Action.Builder(null, btnLabel, toggleIntent).build())
            .build()
    }

    companion object {
        private const val CHANNEL_ID = "fleet_bridge_status"
        private const val NOTIF_ID = 17980
        const val ACTION_TOGGLE_PAUSE = "cc.ginfo.fleet.bridge.TOGGLE_PAUSE"
        const val ACTION_REFRESH = "cc.ginfo.fleet.bridge.REFRESH"
        const val ACTION_AGENT_RESTART = "cc.ginfo.fleet.bridge.AGENT_RESTART"

        /** Restarts the built-in agent with the saved settings (or stops it). */
        fun restartAgent(ctx: Context) {
            try {
                ctx.startForegroundService(Intent(ctx, FleetKeepAliveService::class.java).setAction(ACTION_AGENT_RESTART))
            } catch (_: Throwable) {
            }
        }

        @Volatile
        var runningFlag: Boolean = false
            private set

        fun ensureRunning(ctx: Context) {
            val intent = Intent(ctx, FleetKeepAliveService::class.java).setAction(ACTION_REFRESH)
            try {
                ctx.startForegroundService(intent)
            } catch (_: Throwable) {
                // Ignore background-start restrictions until user opens the app.
            }
        }
    }
}
