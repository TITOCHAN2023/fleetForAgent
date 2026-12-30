package cc.ginfo.fleet.bridge

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent

/** Brings the bridge (and the built-in agent, if enabled) back after a reboot. */
class BootReceiver : BroadcastReceiver() {
    override fun onReceive(ctx: Context, intent: Intent) {
        when (intent.action) {
            Intent.ACTION_BOOT_COMPLETED, Intent.ACTION_MY_PACKAGE_REPLACED ->
                if (AgentConfig.enabled(ctx)) FleetKeepAliveService.ensureRunning(ctx)
        }
    }
}
