package com.zachlatta.intelligence

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.os.SystemClock
import android.util.Log

/**
 * Internal receiver (exported=false) for alarm wakeups, 25 s alarm silence timeouts, and
 * notification swipe dismissals.
 */
class UrgentAlarmReceiver : BroadcastReceiver() {

    override fun onReceive(context: Context, intent: Intent) {
        val action = intent.action ?: return
        val at = SystemClock.uptimeMillis() // before it waits for anything
        val coordinator = AlertRuntime.coordinator(context)
        when (action) {
            ACTION_MORNING_WAKE -> morningWake(
                startService = { NotificationStreamService.start(context) },
                sound = coordinator::onMorningAlarmFired,
                onRefused = { e -> Log.w("UrgentAlarmReceiver", "Service start refused at the end of quiet hours", e) },
            )
            ACTION_SILENCE_TIMEOUT -> {
                val id = intent.getIntExtra(EXTRA_NOTIFICATION_ID, -1)
                if (id >= 0) {
                    coordinator.onSilenceTimeout(id)
                }
            }
            ACTION_NOTIFICATION_DISMISSED -> {
                val convId = intent.getStringExtra(EXTRA_CONVERSATION_ID)
                val notifId = intent.getIntExtra(EXTRA_NOTIFICATION_ID, -1)
                val eventIds = intent.getLongArrayExtra(EXTRA_EVENT_IDS)?.toSet().orEmpty()
                coordinator.onNotificationSwiped(convId, notifId, eventIds, at)
            }
        }
    }

    companion object {
        const val ACTION_MORNING_WAKE = "${BuildConfig.APPLICATION_ID}.ACTION_MORNING_WAKE"
        const val ACTION_SILENCE_TIMEOUT = "${BuildConfig.APPLICATION_ID}.ACTION_SILENCE_TIMEOUT"
        const val ACTION_NOTIFICATION_DISMISSED = "${BuildConfig.APPLICATION_ID}.ACTION_NOTIFICATION_DISMISSED"
        const val EXTRA_NOTIFICATION_ID = "notification_id"
        const val EXTRA_CONVERSATION_ID = "conversation_id"
        const val EXTRA_EVENT_IDS = "event_ids"

        /**
         * Starts the service, then sounds. Without the service Android may freeze the app's process as
         * soon as this receiver returns, in the middle of the alarm. An exact alarm may start it.
         */
        fun morningWake(startService: () -> Unit, sound: () -> Unit, onRefused: (Throwable) -> Unit) {
            NotificationStreamService.startForegroundSafe(startService, onRefused)
            sound()
        }
    }
}
