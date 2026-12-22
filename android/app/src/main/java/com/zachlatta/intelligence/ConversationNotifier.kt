package com.zachlatta.intelligence

import android.Manifest
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.content.ContextCompat
import androidx.core.content.pm.ShortcutManagerCompat

/**
 * Notification channels, the foreground service's status notification, and standard
 * notifications for workflow asks. Tapping a conversation notification opens that run
 * (/workflow-runs/<id>) in MainActivity.
 */
class ConversationNotifier(private val context: Context) {

    companion object {
        const val CHANNEL_SERVICE = "intelligence_service"
        const val CHANNEL_CONVERSATIONS = "intelligence_conversations"
        const val CHANNEL_URGENT = "intelligence_urgent"
        const val SERVICE_NOTIFICATION_ID = 1001

        /** One notification per conversation, kept well clear of [SERVICE_NOTIFICATION_ID]. */
        fun notificationIdFor(conversationId: String, urgent: Boolean = false): Int {
            val h = conversationId.hashCode() and 0x7fffffff
            return if (urgent) 2_000_000 + (h % 1_000_000) else 2000 + (h % 1_000_000)
        }

        fun isUrgent(event: NotificationEvent): Boolean =
            event.urgency.equals("urgent", ignoreCase = true)

        fun channelFor(event: NotificationEvent): String =
            if (isUrgent(event)) CHANNEL_URGENT else CHANNEL_CONVERSATIONS

        fun titleFor(event: NotificationEvent): String =
            event.title.ifBlank { event.conversationTitle }.take(80)
    }

    fun ensureChannels() {
        val nm = context.getSystemService(NotificationManager::class.java) ?: return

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

        val urgentChannel = NotificationChannel(
            CHANNEL_URGENT,
            context.getString(R.string.channel_urgent_name),
            NotificationManager.IMPORTANCE_HIGH,
        ).apply {
            description = context.getString(R.string.channel_urgent_desc)
            enableVibration(true)
            enableLights(true)
            lockscreenVisibility = Notification.VISIBILITY_PUBLIC
        }
        nm.createNotificationChannel(urgentChannel)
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

    fun showConversationNotification(serverUrl: String, event: NotificationEvent) {
        ensureChannels()
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU &&
            ContextCompat.checkSelfPermission(context, Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
        ) {
            return
        }

        val conversationId = event.conversationId.take(64)
        val urlConversationId = UrlNormalizer.conversationIdFromUrl(event.url)
        // The chat is already on screen: the web page shows the new message itself.
        if (ActiveConversationTracker.isConversationVisible(conversationId) ||
            (urlConversationId != null && ActiveConversationTracker.isConversationVisible(urlConversationId))
        ) {
            return
        }

        val urgent = isUrgent(event)
        val channelId = channelFor(event)
        val id = notificationIdFor(conversationId, urgent)
        val openIntent = Intent(context, MainActivity::class.java).apply {
            action = Intent.ACTION_VIEW
            flags = Intent.FLAG_ACTIVITY_SINGLE_TOP or Intent.FLAG_ACTIVITY_CLEAR_TOP
            putExtra(MainActivity.EXTRA_TARGET_URL, UrlNormalizer.resolveTargetUrl(serverUrl, event.url))
        }
        val contentIntent = PendingIntent.getActivity(
            context,
            id,
            openIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )

        val builder = NotificationCompat.Builder(context, channelId)
            .setSmallIcon(R.drawable.ic_intelligence_notif)
            .setCategory(NotificationCompat.CATEGORY_MESSAGE)
            .setContentTitle(titleFor(event))
            .setContentText(event.body)
            .setStyle(NotificationCompat.BigTextStyle().bigText(event.body))
            .setContentIntent(contentIntent)
            .setAutoCancel(true)
            .setPriority(if (urgent) NotificationCompat.PRIORITY_MAX else NotificationCompat.PRIORITY_HIGH)
        // Buttons (Retry on a run where nothing ran) open MainActivity directly, which POSTs the
        // action's route and opens the page it names: Android 12+ blocks starting an activity from a
        // receiver a notification started, so a button must not go through one.
        event.actions.take(3).forEachIndexed { i, action ->
            val actionIntent = Intent(context, MainActivity::class.java).apply {
                this.action = MainActivity.ACTION_NOTIFICATION_BUTTON
                flags = Intent.FLAG_ACTIVITY_SINGLE_TOP or Intent.FLAG_ACTIVITY_CLEAR_TOP
                putExtra(MainActivity.EXTRA_TARGET_URL, UrlNormalizer.resolveTargetUrl(serverUrl, event.url))
                putExtra(MainActivity.EXTRA_ACTION_URL, action.url)
                putExtra(MainActivity.EXTRA_NOTIFICATION_ID, id)
            }
            val pi = PendingIntent.getActivity(
                context,
                id + 1 + i,
                actionIntent,
                PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
            )
            builder.addAction(NotificationCompat.Action.Builder(0, action.title, pi).build())
        }
        val notification = builder.build()

        NotificationManagerCompat.from(context).notify(id, notification)
    }
}
