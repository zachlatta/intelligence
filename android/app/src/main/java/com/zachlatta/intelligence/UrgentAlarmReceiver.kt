package com.zachlatta.intelligence

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent

/**
 * Internal receiver (exported=false) for alarm wakeups, 25 s alarm silence timeouts, and
 * notification swipe dismissals.
 */
class UrgentAlarmReceiver : BroadcastReceiver() {

    override fun onReceive(context: Context, intent: Intent) {
        val action = intent.action ?: return
        val coordinator = AlertRuntime.coordinator(context)
        when (action) {
            ACTION_MORNING_WAKE -> coordinator.onMorningAlarmFired()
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
                coordinator.onNotificationSwiped(convId, notifId, eventIds)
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
    }
}
