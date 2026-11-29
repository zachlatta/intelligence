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
import androidx.core.app.Person
import androidx.core.content.ContextCompat
import androidx.core.content.pm.ShortcutInfoCompat
import androidx.core.content.pm.ShortcutManagerCompat
import androidx.core.graphics.drawable.IconCompat
import java.util.ArrayDeque
import java.util.concurrent.ConcurrentHashMap

/**
 * Manages Android Notification Channels, long-lived dynamic conversation shortcuts,
 * and Android Bubbles (Notification.BubbleMetadata + MessagingStyle) for Grimm chats
 * and workflow asks.
 */
class BubbleNotificationManager(private val context: Context) {

    private data class MessageRecord(
        val text: String,
        val timestamp: Long,
        val senderName: String,
    )

    companion object {
        const val CHANNEL_SERVICE = "intelligence_service"
        const val CHANNEL_CONVERSATIONS = "intelligence_conversations"
        const val SERVICE_NOTIFICATION_ID = 1001
        private const val MAX_MESSAGES_PER_CONVERSATION = 6

        private val history = ConcurrentHashMap<String, ArrayDeque<MessageRecord>>()

        /**
         * Test bubbles still need a conversation shortcut (Android bubbles require one), but it
         * is not a real conversation, so keep it out of the launcher's long-press menu.
         */
        fun excludeFromLauncher(kind: String): Boolean = kind == "test"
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
            setAllowBubbles(true)
        }
        nm.createNotificationChannel(convChannel)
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

    fun showConversationBubble(serverUrl: String, event: NotificationEvent) {
        ensureChannels()
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU &&
            ContextCompat.checkSelfPermission(context, Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
        ) {
            return
        }

        val fullUrl = UrlNormalizer.resolveTargetUrl(serverUrl, event.url)
        val shortcutId = event.conversationId.take(64)
        val displayTitle = event.conversationTitle.ifBlank { event.title }.take(60)
        val icon = IconCompat.createWithResource(context, R.mipmap.ic_launcher)

        val sender = Person.Builder()
            .setKey(shortcutId)
            .setName(displayTitle)
            .setIcon(icon)
            .setImportant(true)
            .build()

        val me = Person.Builder()
            .setKey("me")
            .setName("You")
            .build()

        // 1. Publish a long-lived dynamic conversation shortcut required by Android Bubbles.
        val shortcutIntent = Intent(context, MainActivity::class.java).apply {
            action = Intent.ACTION_VIEW
            putExtra(MainActivity.EXTRA_TARGET_URL, fullUrl)
            putExtra(MainActivity.EXTRA_CONVERSATION_ID, shortcutId)
        }
        val shortcutBuilder = ShortcutInfoCompat.Builder(context, shortcutId)
            .setShortLabel(displayTitle)
            .setLongLabel(event.title.ifBlank { displayTitle })
            .setIcon(icon)
            .setPerson(sender)
            .setLongLived(true)
            .setIntent(shortcutIntent)
        if (excludeFromLauncher(event.kind)) {
            shortcutBuilder.setExcludedFromSurfaces(ShortcutInfoCompat.SURFACE_LAUNCHER)
        }
        val shortcut = shortcutBuilder.build()
        ShortcutManagerCompat.pushDynamicShortcut(context, shortcut)

        // 2. Build the mutable PendingIntent targeting our resizeable BubbleActivity for this chat.
        val bubbleIntent = Intent(context, BubbleActivity::class.java).apply {
            action = Intent.ACTION_VIEW
            putExtra(BubbleActivity.EXTRA_TARGET_URL, fullUrl)
            putExtra(BubbleActivity.EXTRA_CONVERSATION_ID, shortcutId)
            putExtra(BubbleActivity.EXTRA_TITLE, displayTitle)
        }
        val requestCode = notificationIdFor(shortcutId)
        val mutableFlag = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            PendingIntent.FLAG_MUTABLE
        } else {
            0
        }
        val bubblePendingIntent = PendingIntent.getActivity(
            context,
            requestCode,
            bubbleIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or mutableFlag,
        )

        val isVisible = ActiveConversationTracker.isConversationVisible(shortcutId)
        val bubbleMetadata = NotificationCompat.BubbleMetadata.Builder(bubblePendingIntent, icon)
            .setDesiredHeight(640)
            .setAutoExpandBubble(false)
            .setSuppressNotification(isVisible)
            .build()

        // 3. Build MessagingStyle with recent message history for this conversation.
        val nowMs = System.currentTimeMillis()
        val deque = history.computeIfAbsent(shortcutId) { ArrayDeque() }
        synchronized(deque) {
            deque.addLast(MessageRecord(text = event.body, timestamp = nowMs, senderName = displayTitle))
            while (deque.size > MAX_MESSAGES_PER_CONVERSATION) {
                deque.removeFirst()
            }
        }

        val messagingStyle = NotificationCompat.MessagingStyle(me)
            .setConversationTitle(displayTitle)
            .setGroupConversation(false)
        synchronized(deque) {
            for (rec in deque) {
                messagingStyle.addMessage(rec.text, rec.timestamp, sender)
            }
        }

        val contentPendingIntent = PendingIntent.getActivity(
            context,
            requestCode + 1,
            shortcutIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )

        val notification = NotificationCompat.Builder(context, CHANNEL_CONVERSATIONS)
            .setSmallIcon(R.drawable.ic_intelligence_notif)
            .setCategory(NotificationCompat.CATEGORY_MESSAGE)
            .setShortcutId(shortcutId)
            .setStyle(messagingStyle)
            .setBubbleMetadata(bubbleMetadata)
            .setContentIntent(contentPendingIntent)
            .setAutoCancel(true)
            .setOnlyAlertOnce(isVisible)
            .setPriority(NotificationCompat.PRIORITY_HIGH)
            .addPerson(sender)
            .build()

        NotificationManagerCompat.from(context).notify(requestCode, notification)
    }

    private fun notificationIdFor(conversationId: String): Int {
        // Keep well clear of SERVICE_NOTIFICATION_ID (1001).
        val h = conversationId.hashCode() and 0x7fffffff
        return 2000 + (h % 1_000_000)
    }
}
