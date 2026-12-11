package cc.ginfo.fleet.bridge

import android.app.Notification
import android.app.RemoteInput
import android.content.Intent
import android.os.Bundle
import android.service.notification.NotificationListenerService
import android.service.notification.StatusBarNotification
import org.json.JSONArray
import org.json.JSONObject
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.atomic.AtomicReference

class FleetNotificationService : NotificationListenerService() {

    private data class ReplyAction(
        val action: Notification.Action,
        val remoteInput: RemoteInput,
    )

    private val replyActions = ConcurrentHashMap<String, ReplyAction>()

    override fun onListenerConnected() {
        super.onListenerConnected()
        instanceRef.set(this)
        refreshCache()
    }

    override fun onListenerDisconnected() {
        instanceRef.compareAndSet(this, null)
        super.onListenerDisconnected()
    }

    override fun onNotificationPosted(sbn: StatusBarNotification?) {
        if (sbn == null) return
        indexReplyAction(sbn)
    }

    override fun onNotificationRemoved(sbn: StatusBarNotification?) {
        if (sbn != null) replyActions.remove(sbn.key)
    }

    private fun refreshCache() {
        replyActions.clear()
        val list = try {
            activeNotifications ?: emptyArray()
        } catch (_: Throwable) {
            emptyArray()
        }
        for (sbn in list) indexReplyAction(sbn)
    }

    private fun indexReplyAction(sbn: StatusBarNotification) {
        val actions = sbn.notification?.actions ?: return
        for (act in actions) {
            val ri = act.remoteInputs?.firstOrNull()
            if (ri != null && act.actionIntent != null) {
                replyActions[sbn.key] = ReplyAction(act, ri)
                return
            }
        }
    }

    fun listNotifications(limit: Int = 50): JSONArray {
        val arr = JSONArray()
        val list = try {
            activeNotifications ?: emptyArray()
        } catch (_: Throwable) {
            emptyArray()
        }
        list.sortedByDescending { it.postTime }
            .take(limit.coerceIn(1, 100))
            .forEach { sbn ->
                indexReplyAction(sbn)
                val extras = sbn.notification?.extras
                val title = extras?.getCharSequence(Notification.EXTRA_TITLE)?.toString().orEmpty()
                val text = extras?.getCharSequence(Notification.EXTRA_TEXT)?.toString().orEmpty()
                val bigText = extras?.getCharSequence(Notification.EXTRA_BIG_TEXT)?.toString().orEmpty()
                arr.put(
                    JSONObject()
                        .put("key", sbn.key)
                        .put("package", sbn.packageName)
                        .put("time", sbn.postTime)
                        .put("title", title.take(160))
                        .put("text", (if (bigText.isNotEmpty()) bigText else text).take(500))
                        .put("ongoing", sbn.isOngoing)
                        .put("can_reply", replyActions.containsKey(sbn.key)),
                )
            }
        return arr
    }

    fun reply(key: String, text: String): Boolean {
        val target = replyActions[key] ?: run {
            refreshCache()
            replyActions[key]
        } ?: return false
        val intent = Intent()
        val bundle = Bundle().apply {
            putCharSequence(target.remoteInput.resultKey, text)
        }
        RemoteInput.addResultsToIntent(arrayOf(target.remoteInput), intent, bundle)
        return try {
            target.action.actionIntent.send(this, 0, intent)
            true
        } catch (_: Throwable) {
            false
        }
    }

    fun clear(key: String?): Boolean {
        return try {
            if (key.isNullOrBlank() || key == "all") {
                cancelAllNotifications()
            } else {
                cancelNotification(key)
            }
            true
        } catch (_: Throwable) {
            false
        }
    }

    companion object {
        private val instanceRef = AtomicReference<FleetNotificationService?>(null)
        fun instance(): FleetNotificationService? = instanceRef.get()
    }
}
