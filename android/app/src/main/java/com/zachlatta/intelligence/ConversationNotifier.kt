package com.zachlatta.intelligence

import android.Manifest
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.media.AudioAttributes
import android.media.RingtoneManager
import android.os.Build
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.content.ContextCompat
import androidx.core.content.pm.ShortcutManagerCompat
import org.json.JSONArray
import org.json.JSONObject

/**
 * Notification channels, the foreground service's status notification, and standard / alarm
 * notifications for bot notices and workflow asks.
 */
class ConversationNotifier(private val context: Context) : NotificationSink {

    companion object {
        const val CHANNEL_SERVICE = "intelligence_service"
        const val CHANNEL_CONVERSATIONS = "intelligence_conversations"
        /** Legacy channel from v3, deleted on startup/update so phone settings do not show two. */
        const val LEGACY_CHANNEL_URGENT = "intelligence_urgent"
        const val CHANNEL_URGENT_ALARM = "intelligence_urgent_alarm"
        const val CHANNEL_URGENT_SILENT = "intelligence_urgent_silent"
        const val CHANNEL_EMERGENCY_ALARM = "intelligence_emergency_alarm"

        const val SERVICE_NOTIFICATION_ID = 1001
        const val MORNING_URGENT_NOTIFICATION_ID = 1_900_000
        const val LATE_URGENT_NOTIFICATION_ID = 1_900_001

        private const val ACTIVE_ALARMS_PREFS = "intelligence_active_alarms"

        private val URGENT_VIBRATION_PATTERN = longArrayOf(0, 600, 400, 600, 400, 600)
        private val EMERGENCY_VIBRATION_PATTERN = longArrayOf(0, 800, 300, 800, 300, 800)

        /** One notification per (conversation, level), kept well clear of [SERVICE_NOTIFICATION_ID]. */
        fun notificationIdFor(conversationId: String, level: AlertLevel = AlertLevel.NORMAL): Int {
            val h = conversationId.hashCode() and 0x7fffffff
            return when (level) {
                AlertLevel.NORMAL -> 2000 + (h % 1_000_000)
                AlertLevel.URGENT -> 2_000_000 + (h % 1_000_000)
                AlertLevel.EMERGENCY -> 3_000_000 + (h % 1_000_000)
            }
        }

        fun notificationIdFor(conversationId: String, urgent: Boolean): Int =
            notificationIdFor(conversationId, if (urgent) AlertLevel.URGENT else AlertLevel.NORMAL)

        fun alertLevelFor(event: NotificationEvent): AlertLevel = QuietWindow.classify(event)

        fun isUrgent(event: NotificationEvent): Boolean =
            alertLevelFor(event) != AlertLevel.NORMAL

        /**
         * Returns the channel ID for [event]. Only [AlertLevel.URGENT] and [AlertLevel.EMERGENCY]
         * can ever map to the urgent/emergency channels; [AlertLevel.NORMAL] always maps to
         * [CHANNEL_CONVERSATIONS].
         */
        fun channelFor(event: NotificationEvent, quiet: Boolean = false): String =
            when (alertLevelFor(event)) {
                AlertLevel.EMERGENCY -> CHANNEL_EMERGENCY_ALARM
                AlertLevel.URGENT -> if (quiet) CHANNEL_URGENT_SILENT else CHANNEL_URGENT_ALARM
                AlertLevel.NORMAL -> CHANNEL_CONVERSATIONS
            }

        fun titleFor(event: NotificationEvent): String =
            event.title.ifBlank { event.conversationTitle }.take(80)
    }

    fun ensureChannels() {
        val nm = context.getSystemService(NotificationManager::class.java) ?: return

        // Delete the v3 urgent channel so Android Settings does not show duplicates.
        nm.deleteNotificationChannel(LEGACY_CHANNEL_URGENT)

        val serviceChannel = NotificationChannel(
            CHANNEL_SERVICE,
            context.getString(R.string.channel_service_name),
            NotificationManager.IMPORTANCE_MIN,
        ).apply {
            description = context.getString(R.string.channel_service_desc)
            setShowBadge(false)
        }
        nm.createNotificationChannel(serviceChannel)

        val convChannel = NotificationChannel(
            CHANNEL_CONVERSATIONS,
            context.getString(R.string.channel_conversations_name),
            NotificationManager.IMPORTANCE_HIGH,
        ).apply {
            description = context.getString(R.string.channel_conversations_desc)
        }
        nm.createNotificationChannel(convChannel)

        val alarmSound = RingtoneManager.getDefaultUri(RingtoneManager.TYPE_ALARM)
            ?: RingtoneManager.getDefaultUri(RingtoneManager.TYPE_NOTIFICATION)
        val alarmAttrs = AudioAttributes.Builder()
            .setUsage(AudioAttributes.USAGE_ALARM)
            .setContentType(AudioAttributes.CONTENT_TYPE_SONIFICATION)
            .build()

        val urgentAlarmChannel = NotificationChannel(
            CHANNEL_URGENT_ALARM,
            context.getString(R.string.channel_urgent_alarm_name),
            NotificationManager.IMPORTANCE_HIGH,
        ).apply {
            description = context.getString(R.string.channel_urgent_alarm_desc)
            setSound(alarmSound, alarmAttrs)
            enableVibration(true)
            vibrationPattern = URGENT_VIBRATION_PATTERN
            enableLights(true)
            lockscreenVisibility = Notification.VISIBILITY_PUBLIC
        }
        nm.createNotificationChannel(urgentAlarmChannel)

        val urgentSilentChannel = NotificationChannel(
            CHANNEL_URGENT_SILENT,
            context.getString(R.string.channel_urgent_silent_name),
            NotificationManager.IMPORTANCE_DEFAULT,
        ).apply {
            description = context.getString(R.string.channel_urgent_silent_desc)
            setSound(null, null)
            enableVibration(false)
            lockscreenVisibility = Notification.VISIBILITY_PUBLIC
        }
        nm.createNotificationChannel(urgentSilentChannel)

        val emergencyAlarmChannel = NotificationChannel(
            CHANNEL_EMERGENCY_ALARM,
            context.getString(R.string.channel_emergency_alarm_name),
            NotificationManager.IMPORTANCE_HIGH,
        ).apply {
            description = context.getString(R.string.channel_emergency_alarm_desc)
            setSound(alarmSound, alarmAttrs)
            enableVibration(true)
            vibrationPattern = EMERGENCY_VIBRATION_PATTERN
            enableLights(true)
            lockscreenVisibility = Notification.VISIBILITY_PUBLIC
        }
        nm.createNotificationChannel(emergencyAlarmChannel)
    }

    /**
     * Android Bubbles needed a long-lived conversation shortcut per chat. Installs upgraded from
     * that version still hold them (launcher long-press, system Conversations settings), so remove
     * them. The manifest's static Settings shortcut is not dynamic or cached and stays.
     */
    fun removeBubbleShortcuts() {
        val cached = ShortcutManagerCompat.getShortcuts(context, ShortcutManagerCompat.FLAG_MATCH_CACHED)
        if (cached.isNotEmpty()) {
            ShortcutManagerCompat.removeLongLivedShortcuts(context, cached.map { it.id })
        }
        ShortcutManagerCompat.removeAllDynamicShortcuts(context)
    }

    fun buildServiceNotification(statusText: String): Notification {
        ensureChannels()
        val openIntent = Intent(context, MainActivity::class.java).apply {
            flags = Intent.FLAG_ACTIVITY_SINGLE_TOP or Intent.FLAG_ACTIVITY_CLEAR_TOP
        }
        val pi = PendingIntent.getActivity(
            context,
            SERVICE_NOTIFICATION_ID,
            openIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        return NotificationCompat.Builder(context, CHANNEL_SERVICE)
            .setSmallIcon(R.drawable.ic_intelligence_notif)
            .setContentTitle(context.getString(R.string.app_name))
            .setContentText(statusText)
            .setOngoing(true)
            .setSilent(true)
            .setContentIntent(pi)
            .build()
    }

    override fun postNormal(
        notificationId: Int,
        channelId: String,
        event: NotificationEvent,
        silent: Boolean,
    ) {
        if (!canPostNotifications()) return
        ensureChannels()
        val serverUrl = AppPrefs(context).serverUrl
        val eventIds = if (event.id > 0L) longArrayOf(event.id) else longArrayOf()
        // Normal notices can ONLY ever use CHANNEL_CONVERSATIONS.
        val builder = NotificationCompat.Builder(context, CHANNEL_CONVERSATIONS)
            .setSmallIcon(R.drawable.ic_intelligence_notif)
            .setCategory(NotificationCompat.CATEGORY_MESSAGE)
            .setContentTitle(titleFor(event))
            .setContentText(event.body)
            .setStyle(NotificationCompat.BigTextStyle().bigText(event.body))
            .setContentIntent(openPendingIntent(serverUrl, event.url, event.conversationId, notificationId, eventIds))
            .setDeleteIntent(dismissPendingIntent(event.conversationId, notificationId, eventIds))
            .setAutoCancel(true)
            .setPriority(NotificationCompat.PRIORITY_HIGH)
            .setSilent(silent)
        addActions(builder, serverUrl, event, notificationId)
        NotificationManagerCompat.from(context).notify(notificationId, builder.build())
    }

    override fun postSilentUrgent(
        notificationId: Int,
        channelId: String,
        event: NotificationEvent,
        sentTimeLabel: String,
    ) {
        if (!canPostNotifications()) return
        ensureChannels()
        val serverUrl = AppPrefs(context).serverUrl
        val eventIds = if (event.id > 0L) longArrayOf(event.id) else longArrayOf()
        val body = formatBodyWithTime(event.body, sentTimeLabel)
        val builder = NotificationCompat.Builder(context, CHANNEL_URGENT_SILENT)
            .setSmallIcon(R.drawable.ic_intelligence_notif)
            .setCategory(NotificationCompat.CATEGORY_MESSAGE)
            .setContentTitle(titleFor(event))
            .setContentText(body)
            .setStyle(NotificationCompat.BigTextStyle().bigText(body))
            .setContentIntent(openPendingIntent(serverUrl, event.url, event.conversationId, notificationId, eventIds))
            .setDeleteIntent(dismissPendingIntent(event.conversationId, notificationId, eventIds))
            .setAutoCancel(true)
            .setSilent(true)
            .setVisibility(NotificationCompat.VISIBILITY_PUBLIC)
            .setPriority(NotificationCompat.PRIORITY_DEFAULT)
        addActions(builder, serverUrl, event, notificationId)
        NotificationManagerCompat.from(context).notify(notificationId, builder.build())
    }

    override fun postAlarm(
        notificationId: Int,
        channelId: String,
        event: NotificationEvent,
        sentTimeLabel: String,
    ) {
        if (!canPostNotifications()) return
        ensureChannels()
        val serverUrl = AppPrefs(context).serverUrl
        val eventIds = if (event.id > 0L) longArrayOf(event.id) else longArrayOf()
        val title = titleFor(event)
        val body = formatBodyWithTime(event.body, sentTimeLabel)
        val safeChannel = when (channelId) {
            CHANNEL_EMERGENCY_ALARM, CHANNEL_URGENT_ALARM -> channelId
            else -> CHANNEL_URGENT_ALARM
        }
        saveAlarmSnapshot(notificationId, event.conversationId, title, body, event.url, eventIds, event.actions)

        val builder = NotificationCompat.Builder(context, safeChannel)
            .setSmallIcon(R.drawable.ic_intelligence_notif)
            .setCategory(NotificationCompat.CATEGORY_ALARM)
            .setContentTitle(title)
            .setContentText(body)
            .setStyle(NotificationCompat.BigTextStyle().bigText(body))
            .setContentIntent(openPendingIntent(serverUrl, event.url, event.conversationId, notificationId, eventIds))
            .setDeleteIntent(dismissPendingIntent(event.conversationId, notificationId, eventIds))
            .setAutoCancel(true)
            .setVisibility(NotificationCompat.VISIBILITY_PUBLIC)
            .setPriority(NotificationCompat.PRIORITY_MAX)
        addActions(builder, serverUrl, event, notificationId)
        val notification = builder.build().apply {
            // Loop the alarm channel's tone + vibration until opened, swiped, or silenced after 25 s.
            flags = flags or Notification.FLAG_INSISTENT
        }
        NotificationManagerCompat.from(context).notify(notificationId, notification)
    }

    override fun postSummaryAlarm(
        notificationId: Int,
        channelId: String,
        title: String,
        lines: List<String>,
        targetUrl: String,
        eventIds: Set<Long>,
    ) {
        if (!canPostNotifications()) return
        ensureChannels()
        val serverUrl = AppPrefs(context).serverUrl
        val idArray = eventIds.toLongArray()
        val body = lines.joinToString("\n")
        val safeChannel = when (channelId) {
            CHANNEL_EMERGENCY_ALARM, CHANNEL_URGENT_ALARM -> channelId
            else -> CHANNEL_URGENT_ALARM
        }
        saveAlarmSnapshot(notificationId, "", title, body, targetUrl, idArray, emptyList())

        val inbox = NotificationCompat.InboxStyle().setBigContentTitle(title)
        for (line in lines.take(7)) {
            inbox.addLine(line)
        }
        val builder = NotificationCompat.Builder(context, safeChannel)
            .setSmallIcon(R.drawable.ic_intelligence_notif)
            .setCategory(NotificationCompat.CATEGORY_ALARM)
            .setContentTitle(title)
            .setContentText(lines.firstOrNull().orEmpty())
            .setStyle(inbox)
            .setContentIntent(openPendingIntent(serverUrl, targetUrl, "", notificationId, idArray))
            .setDeleteIntent(dismissPendingIntent("", notificationId, idArray))
            .setAutoCancel(true)
            .setVisibility(NotificationCompat.VISIBILITY_PUBLIC)
            .setPriority(NotificationCompat.PRIORITY_MAX)
        val notification = builder.build().apply {
            flags = flags or Notification.FLAG_INSISTENT
        }
        NotificationManagerCompat.from(context).notify(notificationId, notification)
    }

    override fun silenceAlarm(notificationId: Int) {
        val nm = NotificationManagerCompat.from(context)
        // Cancel first to guarantee Android stops FLAG_INSISTENT sound and vibration immediately.
        nm.cancel(notificationId)
        val snap = takeAlarmSnapshot(notificationId) ?: return
        if (!canPostNotifications()) return
        ensureChannels()
        val serverUrl = AppPrefs(context).serverUrl
        val builder = NotificationCompat.Builder(context, CHANNEL_URGENT_SILENT)
            .setSmallIcon(R.drawable.ic_intelligence_notif)
            .setCategory(NotificationCompat.CATEGORY_MESSAGE)
            .setContentTitle(snap.title)
            .setContentText(snap.body)
            .setStyle(NotificationCompat.BigTextStyle().bigText(snap.body))
            .setContentIntent(openPendingIntent(serverUrl, snap.url, snap.conversationId, notificationId, snap.eventIds))
            .setDeleteIntent(dismissPendingIntent(snap.conversationId, notificationId, snap.eventIds))
            .setAutoCancel(true)
            .setSilent(true)
            .setVisibility(NotificationCompat.VISIBILITY_PUBLIC)
            .setPriority(NotificationCompat.PRIORITY_DEFAULT)
        snap.actions.take(3).forEachIndexed { i, action ->
            builder.addAction(actionButton(serverUrl, snap.url, action, notificationId, i))
        }
        nm.notify(notificationId, builder.build())
    }

    override fun cancel(notificationId: Int) {
        clearAlarmSnapshot(notificationId)
        NotificationManagerCompat.from(context).cancel(notificationId)
    }

    private fun canPostNotifications(): Boolean =
        Build.VERSION.SDK_INT < Build.VERSION_CODES.TIRAMISU ||
            ContextCompat.checkSelfPermission(context, Manifest.permission.POST_NOTIFICATIONS) == PackageManager.PERMISSION_GRANTED

    private fun formatBodyWithTime(body: String, sentTimeLabel: String): String {
        if (sentTimeLabel.isBlank()) return body
        return if (body.isBlank()) "Sent $sentTimeLabel" else "Sent $sentTimeLabel — $body"
    }

    private fun openPendingIntent(
        serverUrl: String,
        url: String,
        conversationId: String,
        notificationId: Int,
        eventIds: LongArray,
    ): PendingIntent {
        val openIntent = Intent(context, MainActivity::class.java).apply {
            action = Intent.ACTION_VIEW
            flags = Intent.FLAG_ACTIVITY_SINGLE_TOP or Intent.FLAG_ACTIVITY_CLEAR_TOP
            putExtra(MainActivity.EXTRA_TARGET_URL, UrlNormalizer.resolveTargetUrl(serverUrl, url))
            putExtra(MainActivity.EXTRA_NOTIFICATION_ID, notificationId)
            if (conversationId.isNotBlank()) {
                putExtra(MainActivity.EXTRA_CONVERSATION_ID, conversationId)
            }
            if (eventIds.isNotEmpty()) {
                putExtra(MainActivity.EXTRA_EVENT_IDS, eventIds)
            }
        }
        return PendingIntent.getActivity(
            context,
            notificationId,
            openIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
    }

    private fun dismissPendingIntent(
        conversationId: String,
        notificationId: Int,
        eventIds: LongArray,
    ): PendingIntent {
        val dismissIntent = Intent(context, UrgentAlarmReceiver::class.java).apply {
            action = UrgentAlarmReceiver.ACTION_NOTIFICATION_DISMISSED
            putExtra(UrgentAlarmReceiver.EXTRA_NOTIFICATION_ID, notificationId)
            if (conversationId.isNotBlank()) {
                putExtra(UrgentAlarmReceiver.EXTRA_CONVERSATION_ID, conversationId)
            }
            if (eventIds.isNotEmpty()) {
                putExtra(UrgentAlarmReceiver.EXTRA_EVENT_IDS, eventIds)
            }
        }
        return PendingIntent.getBroadcast(
            context,
            notificationId + 500_000,
            dismissIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
    }

    private fun addActions(
        builder: NotificationCompat.Builder,
        serverUrl: String,
        event: NotificationEvent,
        notificationId: Int,
    ) {
        event.actions.take(3).forEachIndexed { i, action ->
            builder.addAction(actionButton(serverUrl, event.url, action, notificationId, i))
        }
    }

    private fun actionButton(
        serverUrl: String,
        targetUrl: String,
        action: NotificationAction,
        notificationId: Int,
        index: Int,
    ): NotificationCompat.Action {
        val actionIntent = Intent(context, MainActivity::class.java).apply {
            this.action = MainActivity.ACTION_NOTIFICATION_BUTTON
            flags = Intent.FLAG_ACTIVITY_SINGLE_TOP or Intent.FLAG_ACTIVITY_CLEAR_TOP
            putExtra(MainActivity.EXTRA_TARGET_URL, UrlNormalizer.resolveTargetUrl(serverUrl, targetUrl))
            putExtra(MainActivity.EXTRA_ACTION_URL, action.url)
            putExtra(MainActivity.EXTRA_NOTIFICATION_ID, notificationId)
        }
        val pi = PendingIntent.getActivity(
            context,
            notificationId + 1 + index,
            actionIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        return NotificationCompat.Action.Builder(0, action.title, pi).build()
    }

    private data class AlarmSnapshot(
        val conversationId: String,
        val title: String,
        val body: String,
        val url: String,
        val eventIds: LongArray,
        val actions: List<NotificationAction>,
    )

    private fun saveAlarmSnapshot(
        notificationId: Int,
        conversationId: String,
        title: String,
        body: String,
        url: String,
        eventIds: LongArray,
        actions: List<NotificationAction>,
    ) {
        val obj = JSONObject().apply {
            put("conversationId", conversationId)
            put("title", title)
            put("body", body)
            put("url", url)
            val ids = JSONArray()
            for (id in eventIds) ids.put(id)
            put("eventIds", ids)
            if (actions.isNotEmpty()) {
                val acts = JSONArray()
                for (a in actions) {
                    acts.put(
                        JSONObject().apply {
                            put("action", a.action)
                            put("title", a.title)
                            put("url", a.url)
                        },
                    )
                }
                put("actions", acts)
            }
        }
        context.applicationContext
            .getSharedPreferences(ACTIVE_ALARMS_PREFS, Context.MODE_PRIVATE)
            .edit()
            .putString(notificationId.toString(), obj.toString())
            .apply()
    }

    private fun takeAlarmSnapshot(notificationId: Int): AlarmSnapshot? {
        val sp = context.applicationContext.getSharedPreferences(ACTIVE_ALARMS_PREFS, Context.MODE_PRIVATE)
        val raw = sp.getString(notificationId.toString(), null) ?: return null
        sp.edit().remove(notificationId.toString()).apply()
        return try {
            val obj = JSONObject(raw)
            val idsArr = obj.optJSONArray("eventIds")
            val ids = if (idsArr != null) {
                LongArray(idsArr.length()) { idsArr.optLong(it, 0L) }
            } else {
                longArrayOf()
            }
            AlarmSnapshot(
                conversationId = obj.optString("conversationId", ""),
                title = obj.optString("title", ""),
                body = obj.optString("body", ""),
                url = obj.optString("url", ""),
                eventIds = ids,
                actions = SseParser.parseActions(obj.optJSONArray("actions")),
            )
        } catch (_: Exception) {
            null
        }
    }

    private fun clearAlarmSnapshot(notificationId: Int) {
        context.applicationContext
            .getSharedPreferences(ACTIVE_ALARMS_PREFS, Context.MODE_PRIVATE)
            .edit()
            .remove(notificationId.toString())
            .apply()
    }
}
