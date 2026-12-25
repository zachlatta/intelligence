package com.zachlatta.intelligence

import android.Manifest
import android.annotation.SuppressLint
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.SharedPreferences
import android.content.pm.PackageManager
import android.os.Build
import android.os.Bundle
import android.provider.Settings
import android.service.notification.StatusBarNotification
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.app.Person
import androidx.core.content.ContextCompat
import androidx.core.content.LocusIdCompat
import androidx.core.content.pm.ShortcutInfoCompat
import androidx.core.content.pm.ShortcutManagerCompat
import org.json.JSONArray
import org.json.JSONObject
import java.util.concurrent.ConcurrentHashMap

/**
 * Notification channels, the foreground service's status notification, Android conversation bubbles
 * for bots (one bubble per bot with its picture and name), and standard / alarm notifications for
 * bot notices and workflow asks.
 *
 * Bubbles change how a bot notice looks, never whether or when it sounds: all alarm, quiet-hours,
 * morning-wake, emergency, and silent-restore rules stay owned by [AlertCoordinator] and [AlarmRinger].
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
        private const val BUBBLE_STATE_PREFS = "intelligence_bubble_state"
        private const val EXTRA_NOTIF_EVENT_ID = "intelligence.notif_event_id"
        private const val EXTRA_NOTIF_CONVERSATION_ID = "intelligence.notif_conversation_id"
        private const val KEY_READ_PREFIX = "read_"
        private const val KEY_DISMISSED_PREFIX = "dismissed_"

        private const val MAX_MESSAGES_PER_CONVERSATION = 10
        private const val BUBBLE_DESIRED_HEIGHT_DP = 640
        private const val BUBBLE_ACTIVITY_REQ_OFFSET = 400_000
        private const val BUBBLE_DISMISS_REQ_OFFSET = 600_000

        private val messageHistory = BubblePolicy.BubbleMessageHistory(MAX_MESSAGES_PER_CONVERSATION)
        private val lastNormalEvents = ConcurrentHashMap<Int, NotificationEvent>()
        private val pendingBubbleHosts = ConcurrentHashMap<String, BubblePolicy.PendingBubbleHost>()
        private val botPostLock = Any()

        /**
         * Every notice is in this one group, under a silent summary of the app's own. Otherwise Android
         * makes a group once a few wait, whose summary sounds by itself when notices are shown again.
         */
        private const val GROUP_NOTICES = "intelligence_notices"
        const val GROUP_SUMMARY_ID = 1002

        /** One notification per (conversation, level), kept well clear of [SERVICE_NOTIFICATION_ID]. */
        fun notificationIdFor(conversationId: String, level: AlertLevel = AlertLevel.NORMAL): Int {
            val h = conversationId.hashCode() and 0x7fffffff
            return when (level) {
                AlertLevel.NORMAL -> 2000 + (h % 1_000_000)
                AlertLevel.URGENT -> 2_000_000 + (h % 1_000_000)
                AlertLevel.EMERGENCY -> 3_000_000 + (h % 1_000_000)
            }
        }

        fun titleFor(event: NotificationEvent): String =
            event.title.ifBlank { event.conversationTitle }.take(80)

        fun bubbleSettingsIntent(context: Context): Intent {
            val bubbleIntent = Intent(Settings.ACTION_APP_NOTIFICATION_BUBBLE_SETTINGS).apply {
                putExtra(Settings.EXTRA_APP_PACKAGE, context.packageName)
            }
            if (bubbleIntent.resolveActivity(context.packageManager) != null) {
                return bubbleIntent
            }
            return Intent(Settings.ACTION_APP_NOTIFICATION_SETTINGS).apply {
                putExtra(Settings.EXTRA_APP_PACKAGE, context.packageName)
            }
        }

        private fun markerFrom(sbn: StatusBarNotification): String {
            val eventId = sbn.notification.extras?.getLong(EXTRA_NOTIF_EVENT_ID, 0L) ?: 0L
            return if (eventId != 0L) "ev:$eventId:${sbn.postTime}" else "post:${sbn.postTime}"
        }
    }

    private fun statePrefs(): SharedPreferences =
        context.applicationContext.getSharedPreferences(BUBBLE_STATE_PREFS, Context.MODE_PRIVATE)

    private fun isNotificationRead(sbn: StatusBarNotification): Boolean =
        statePrefs().getString(KEY_READ_PREFIX + sbn.id, null) == markerFrom(sbn)

    private fun markNotificationRead(sbn: StatusBarNotification) {
        statePrefs().edit().putString(KEY_READ_PREFIX + sbn.id, markerFrom(sbn)).apply()
    }

    private fun isNotificationDismissed(sbn: StatusBarNotification): Boolean =
        statePrefs().getString(KEY_DISMISSED_PREFIX + sbn.id, null) == markerFrom(sbn)

    private fun markNotificationDismissed(sbn: StatusBarNotification) {
        statePrefs().edit().putString(KEY_DISMISSED_PREFIX + sbn.id, markerFrom(sbn)).apply()
    }

    private fun clearNotificationState(notificationId: Int) {
        statePrefs().edit()
            .remove(KEY_READ_PREFIX + notificationId)
            .remove(KEY_DISMISSED_PREFIX + notificationId)
            .apply()
    }

    fun ensureChannels() {
        val nm = context.getSystemService(NotificationManager::class.java) ?: return

        // Delete the v3 urgent channel so Android Settings does not show duplicates.
        nm.deleteNotificationChannel(LEGACY_CHANNEL_URGENT)

        // Android itself raises a foreground service's channel from MIN to LOW, and would raise one with a
        // new id too, so the id stays: at LOW it makes no sound and never pops up. The sound and vibration
        // set here reach new installs only, where they matter if the owner raises the channel.
        val serviceChannel = NotificationChannel(
            CHANNEL_SERVICE,
            context.getString(R.string.channel_service_name),
            NotificationManager.IMPORTANCE_MIN,
        ).apply {
            description = context.getString(R.string.channel_service_desc)
            setSound(null, null)
            enableVibration(false)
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

        // The alarm channels have no sound or vibration of their own: AlarmRinger plays both.
        val urgentAlarmChannel = NotificationChannel(
            CHANNEL_URGENT_ALARM,
            context.getString(R.string.channel_urgent_alarm_name),
            NotificationManager.IMPORTANCE_HIGH,
        ).apply {
            description = context.getString(R.string.channel_urgent_alarm_desc)
            setSound(null, null)
            enableVibration(false)
            enableLights(true)
            lockscreenVisibility = Notification.VISIBILITY_PUBLIC
            setAllowBubbles(true)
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
            setAllowBubbles(true)
        }
        nm.createNotificationChannel(urgentSilentChannel)

        val emergencyAlarmChannel = NotificationChannel(
            CHANNEL_EMERGENCY_ALARM,
            context.getString(R.string.channel_emergency_alarm_name),
            NotificationManager.IMPORTANCE_HIGH,
        ).apply {
            description = context.getString(R.string.channel_emergency_alarm_desc)
            setSound(null, null)
            enableVibration(false)
            enableLights(true)
            lockscreenVisibility = Notification.VISIBILITY_PUBLIC
            setAllowBubbles(true)
        }
        nm.createNotificationChannel(emergencyAlarmChannel)
    }

    /**
     * Drops leftover conversation shortcuts from older versions (such as retired Grimm or workflow
     * shortcuts) while keeping active bot conversation shortcuts ("bot-*") and the manifest's
     * static Settings shortcut intact.
     */
    fun pruneLegacyShortcuts() {
        val cached = ShortcutManagerCompat.getShortcuts(context, ShortcutManagerCompat.FLAG_MATCH_CACHED)
        val staleCached = cached.map { it.id }.filter { BubblePolicy.isLegacyShortcutId(it) }
        if (staleCached.isNotEmpty()) {
            ShortcutManagerCompat.removeLongLivedShortcuts(context, staleCached)
        }
        val dynamic = ShortcutManagerCompat.getDynamicShortcuts(context)
        val staleDynamic = dynamic.map { it.id }.filter { BubblePolicy.isLegacyShortcutId(it) }
        if (staleDynamic.isNotEmpty()) {
            ShortcutManagerCompat.removeDynamicShortcuts(context, staleDynamic)
        }
    }

    private fun readBubbleSettings(nm: NotificationManager?): Pair<Boolean, Int> {
        if (nm == null) return true to NotificationManager.BUBBLE_PREFERENCE_NONE
        return if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            nm.areBubblesEnabled() to nm.bubblePreference
        } else {
            @Suppress("DEPRECATION")
            val pref = if (nm.areBubblesAllowed()) {
                NotificationManager.BUBBLE_PREFERENCE_ALL
            } else {
                NotificationManager.BUBBLE_PREFERENCE_NONE
            }
            true to pref
        }
    }

    fun describeBubbleSettings(): String {
        val (enabled, pref) = readBubbleSettings(context.getSystemService(NotificationManager::class.java))
        return BubblePolicy.describeBubbleSettings(
            sdkInt = Build.VERSION.SDK_INT,
            bubblesEnabledSystem = enabled,
            bubblePreference = pref,
        )
    }

    private fun canConversationBubble(
        nm: NotificationManager?,
        channelId: String,
        shortcutId: String,
    ): Boolean {
        if (nm == null) return false
        val convChannelCanBubble = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
            nm.getNotificationChannel(channelId, shortcutId)
                ?.takeIf { it.conversationId == shortcutId }
                ?.canBubble()
        } else {
            null
        }
        val (enabled, pref) = readBubbleSettings(nm)
        return BubblePolicy.canConversationBubble(
            sdkInt = Build.VERSION.SDK_INT,
            bubblesEnabledSystem = enabled,
            bubblePreference = pref,
            conversationChannelCanBubble = convChannelCanBubble,
        )
    }

    fun buildServiceNotification(statusText: String): Notification {
        ensureChannels()
        val openIntent = Intent().setClassName(context, MainActivity.NOTICE_OPEN).apply {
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
            .setOnlyAlertOnce(true)
            .setPriority(NotificationCompat.PRIORITY_MIN)
            .setShowWhen(false)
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
        if (BubblePolicy.isBotConversation(event)) {
            postBotBubbleNotification(
                notificationId = notificationId,
                channelId = CHANNEL_CONVERSATIONS,
                event = event,
                silent = silent,
                sentTimeLabel = "",
                isAlarm = false,
            )
            return
        }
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
        addActions(builder, serverUrl, event, eventIds, notificationId)
        show(notificationId, builder)
    }

    override fun postSilentUrgent(
        notificationId: Int,
        channelId: String,
        event: NotificationEvent,
        sentTimeLabel: String,
    ) {
        if (!canPostNotifications()) return
        ensureChannels()
        if (BubblePolicy.isBotConversation(event)) {
            postBotBubbleNotification(
                notificationId = notificationId,
                channelId = CHANNEL_URGENT_SILENT,
                event = event,
                silent = true,
                sentTimeLabel = sentTimeLabel,
                isAlarm = false,
            )
            return
        }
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
        addActions(builder, serverUrl, event, eventIds, notificationId)
        show(notificationId, builder)
    }

    override fun postAlarm(
        notificationId: Int,
        channelId: String,
        event: NotificationEvent,
        sentTimeLabel: String,
    ) {
        if (!canPostNotifications()) return
        showAlarm(notificationId, channelId, event, sentTimeLabel)
        ring(notificationId, alarmChannel(channelId))
    }

    override fun showSounding(notificationId: Int, channelId: String, event: NotificationEvent) {
        if (canPostNotifications()) showAlarm(notificationId, channelId, event, sentTimeLabel = "")
    }

    private fun alarmChannel(channelId: String): String = when (channelId) {
        CHANNEL_EMERGENCY_ALARM, CHANNEL_URGENT_ALARM -> channelId
        else -> CHANNEL_URGENT_ALARM
    }

    private fun showAlarm(notificationId: Int, channelId: String, event: NotificationEvent, sentTimeLabel: String) {
        ensureChannels()
        val serverUrl = AppPrefs(context).serverUrl
        val eventIds = if (event.id > 0L) longArrayOf(event.id) else longArrayOf()
        val title = titleFor(event)
        val body = formatBodyWithTime(event.body, sentTimeLabel)
        val safeChannel = alarmChannel(channelId)
        saveAlarmSnapshot(
            notificationId = notificationId,
            event = event,
            title = title,
            body = body,
            sentTimeLabel = sentTimeLabel,
            eventIds = eventIds,
        )

        if (BubblePolicy.isBotConversation(event)) {
            postBotBubbleNotification(
                notificationId = notificationId,
                channelId = safeChannel,
                event = event,
                silent = false,
                sentTimeLabel = sentTimeLabel,
                isAlarm = true,
            )
            return
        }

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
        addActions(builder, serverUrl, event, eventIds, notificationId)
        show(notificationId, builder)
    }

    override fun postSummaryAlarm(
        notificationId: Int,
        channelId: String,
        title: String,
        lines: List<String>,
        targetUrl: String,
    ) {
        if (!canPostNotifications()) return
        ensureChannels()
        val serverUrl = AppPrefs(context).serverUrl
        // It lists notices that stay in the shade on their own, so it carries none of their ids:
        // swiping the list away does not dismiss them.
        val noIds = longArrayOf()
        val body = lines.joinToString("\n")
        val safeChannel = when (channelId) {
            CHANNEL_EMERGENCY_ALARM, CHANNEL_URGENT_ALARM -> channelId
            else -> CHANNEL_URGENT_ALARM
        }
        saveSummaryAlarmSnapshot(notificationId, title, body, targetUrl)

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
            .setContentIntent(openPendingIntent(serverUrl, targetUrl, "", notificationId, noIds))
            .setDeleteIntent(dismissPendingIntent("", notificationId, noIds))
            .setAutoCancel(true)
            .setVisibility(NotificationCompat.VISIBILITY_PUBLIC)
            .setPriority(NotificationCompat.PRIORITY_MAX)
        show(notificationId, builder)
        ring(notificationId, safeChannel)
    }

    override fun soundingSince(notificationId: Int): Long? = AlarmRinger.soundingSince(notificationId)

    override fun silenceAlarm(notificationId: Int) {
        AlarmRinger.stop(notificationId)
        val snap = takeAlarmSnapshot(notificationId) ?: return // it is not sounding
        if (!canPostNotifications()) return
        ensureChannels()
        val snapEvent = snap.toEvent()
        if (snapEvent != null && BubblePolicy.isBotConversation(snapEvent)) {
            postBotBubbleNotification(
                notificationId = notificationId,
                channelId = CHANNEL_URGENT_SILENT,
                event = snapEvent,
                silent = true,
                sentTimeLabel = snap.sentTimeLabel,
                isAlarm = false,
                preserveOnlyIfHostingBubble = true,
            )
            return
        }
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
            builder.addAction(actionButton(serverUrl, snap.url, action, snap.conversationId, snap.eventIds, notificationId, i))
        }
        show(notificationId, builder)
    }

    override fun cancel(notificationId: Int) = synchronized(botPostLock) {
        AlarmRinger.stop(notificationId)
        clearAlarmSnapshot(notificationId)
        messageHistory.removeByNotificationId(notificationId)
        lastNormalEvents.remove(notificationId)
        if (preserveIfHostingOpenBubble(notificationId)) return@synchronized
        clearPendingHostForNotificationId(notificationId)
        clearNotificationState(notificationId)
        NotificationManagerCompat.from(context).cancel(notificationId)
        dropSummaryAfter(notificationId)
    }

    override fun cancelKeepingOpenBubble(notificationId: Int) = synchronized(botPostLock) {
        AlarmRinger.stop(notificationId)
        clearAlarmSnapshot(notificationId)
        // Always scrub history when read in an open bubble so old read lines never return later.
        messageHistory.removeByNotificationId(notificationId)
        lastNormalEvents.remove(notificationId)
        if (preserveIfHostingOpenBubble(notificationId)) return@synchronized
        clearPendingHostForNotificationId(notificationId)
        clearNotificationState(notificationId)
        NotificationManagerCompat.from(context).cancel(notificationId)
        dropSummaryAfter(notificationId)
    }

    override fun cancelForRepost(notificationId: Int) = synchronized(botPostLock) {
        // 8 AM promotion cancels the silent placeholder before reposting on the alarm channel.
        // Not a read/dismiss: keep messageHistory and lastNormalEvents intact.
        AlarmRinger.stop(notificationId)
        clearAlarmSnapshot(notificationId)
        clearPendingHostForNotificationId(notificationId)
        clearNotificationState(notificationId)
        NotificationManagerCompat.from(context).cancel(notificationId)
        dropSummaryAfter(notificationId)
    }

    override fun forgetReadEvents(eventIds: Set<Long>) = synchronized(botPostLock) {
        messageHistory.removeByEventIds(eventIds)
        val iter = lastNormalEvents.entries.iterator()
        while (iter.hasNext()) {
            val ev = iter.next().value
            if (ev.id > 0L && ev.id in eventIds) {
                iter.remove()
            }
        }
    }

    override fun dismissed(notificationId: Int) = synchronized(botPostLock) {
        AlarmRinger.stop(notificationId)
        clearAlarmSnapshot(notificationId)
        messageHistory.removeByNotificationId(notificationId)
        lastNormalEvents.remove(notificationId)
        clearPendingHostForNotificationId(notificationId)
        clearNotificationState(notificationId)
        dropSummaryAfter(notificationId)
    }

    fun onBubbleDismissed(conversationId: String) = synchronized(botPostLock) {
        val id = conversationId.take(64)
        pendingBubbleHosts.remove(id)
        for (alias in ActiveConversationTracker.aliasesFor(id)) {
            pendingBubbleHosts.remove(alias.take(64))
        }
        val nm = context.getSystemService(NotificationManager::class.java) ?: return@synchronized
        val idsToCheck = setOf(
            notificationIdFor(id, AlertLevel.NORMAL),
            notificationIdFor(id, AlertLevel.URGENT),
            notificationIdFor(id, AlertLevel.EMERGENCY),
        )
        for (sbn in nm.activeNotifications) {
            if (sbn.id in idsToCheck) {
                markNotificationDismissed(sbn)
            }
        }
    }

    private fun preserveIfHostingOpenBubble(notificationId: Int): Boolean {
        val nm = context.getSystemService(NotificationManager::class.java) ?: return false
        val sbn = nm.activeNotifications.firstOrNull { it.id == notificationId } ?: return false
        val isLiveBubbleHost = (sbn.notification.flags and Notification.FLAG_BUBBLE) != 0 &&
            !isNotificationDismissed(sbn)
        if (!isLiveBubbleHost) return false
        val convId = sbn.notification.extras?.getString(EXTRA_NOTIF_CONVERSATION_ID)
            ?: sbn.notification.shortcutId
            ?: return false
        val aliases = ActiveConversationTracker.aliasesFor(convId)
        if (!ActiveConversationTracker.isAnyConversationVisibleInBubble(aliases)) {
            return false
        }
        markNotificationRead(sbn)
        return true
    }

    private fun clearPendingHostForNotificationId(notificationId: Int) {
        val iter = pendingBubbleHosts.entries.iterator()
        while (iter.hasNext()) {
            if (iter.next().value.notificationId == notificationId) {
                iter.remove()
            }
        }
    }

    @SuppressLint("MissingPermission")
    private fun postBotBubbleNotification(
        notificationId: Int,
        channelId: String,
        event: NotificationEvent,
        silent: Boolean,
        sentTimeLabel: String,
        isAlarm: Boolean,
        preserveOnlyIfHostingBubble: Boolean = false,
    ) = synchronized(botPostLock) {
        val shortcutId = event.conversationId.take(64)
        val urlConversationId = UrlNormalizer.conversationIdFromUrl(event.url)
        ActiveConversationTracker.registerBotAlias(shortcutId, urlConversationId)

        val aliases = ActiveConversationTracker.aliasesFor(shortcutId)
        val isVisibleInBubble = ActiveConversationTracker.isAnyConversationVisibleInBubble(aliases)

        val nm = context.getSystemService(NotificationManager::class.java)
        val normalId = notificationIdFor(shortcutId, AlertLevel.NORMAL)
        val urgentId = notificationIdFor(shortcutId, AlertLevel.URGENT)
        val emergencyId = notificationIdFor(shortcutId, AlertLevel.EMERGENCY)

        val nowMs = System.currentTimeMillis()
        val active = nm?.activeNotifications.orEmpty()
        var activeNormal = false
        var activeUrgent = false
        var activeUrgentUnread = false
        var activeEmergency = false
        var activeEmergencyUnread = false
        val botSnapshots = mutableListOf<BubblePolicy.ActiveBotNotification>()

        for (sbn in active) {
            if (sbn.id != normalId && sbn.id != urgentId && sbn.id != emergencyId) continue
            when (sbn.id) {
                normalId -> activeNormal = true
                urgentId -> {
                    activeUrgent = true
                    if (!isNotificationRead(sbn)) activeUrgentUnread = true
                }
                emergencyId -> {
                    activeEmergency = true
                    if (!isNotificationRead(sbn)) activeEmergencyUnread = true
                }
            }
            botSnapshots.add(
                BubblePolicy.ActiveBotNotification(
                    id = sbn.id,
                    hasBubbleFlag = (sbn.notification.flags and Notification.FLAG_BUBBLE) != 0,
                    isDismissed = isNotificationDismissed(sbn),
                ),
            )
        }

        val pendingHost = pendingBubbleHosts[shortcutId]
        val pendingBubblesAllowed = if (pendingHost != null) {
            val pendingChannel = if (pendingHost.isUrgent) CHANNEL_URGENT_ALARM else CHANNEL_CONVERSATIONS
            canConversationBubble(nm, pendingChannel, shortcutId)
        } else {
            false
        }
        if (pendingHost != null) {
            val matching = botSnapshots.firstOrNull { it.id == pendingHost.notificationId }
            if (matching != null && (matching.hasBubbleFlag || matching.isDismissed)) {
                pendingBubbleHosts.remove(shortcutId, pendingHost)
            } else if (BubblePolicy.isPendingBubbleHostActive(pendingHost, botSnapshots, pendingBubblesAllowed, nowMs)) {
                if (matching == null) {
                    when (pendingHost.notificationId) {
                        normalId -> activeNormal = true
                        urgentId -> {
                            activeUrgent = true
                            activeUrgentUnread = true
                        }
                        emergencyId -> {
                            activeEmergency = true
                            activeEmergencyUnread = true
                        }
                    }
                }
            } else if (nowMs - pendingHost.postedAtMs > BubblePolicy.PENDING_BUBBLE_FLAG_WINDOW_MS || !pendingBubblesAllowed) {
                pendingBubbleHosts.remove(shortcutId, pendingHost)
            }
        }

        val activeBubbleHostId = BubblePolicy.detectActiveBubbleHost(
            activeNotifications = botSnapshots,
            normalId = normalId,
            urgentId = urgentId,
            emergencyId = emergencyId,
            pendingBubbleHost = pendingHost,
            bubblesAllowed = pendingBubblesAllowed,
            nowMs = nowMs,
        )

        val attachBubble: Boolean
        val cancelBeforePostingId: Int?
        val demoteToShadeWithoutBubbleId: Int?
        if (preserveOnlyIfHostingBubble) {
            attachBubble = activeBubbleHostId == notificationId
            cancelBeforePostingId = null
            demoteToShadeWithoutBubbleId = null
        } else {
            // Visibility suppression (and emergency bypass) is already enforced by AlertCoordinator;
            // we pass isVisibleInMain = false so repostSilently/emergency always post, while keeping
            // isVisibleInBubble accurate so emergency never disturbs or duplicates an open bubble.
            val plan = BubblePolicy.planBotNotification(
                event = event,
                isVisibleInMain = false,
                isVisibleInBubble = isVisibleInBubble,
                activeNormal = activeNormal,
                activeUrgent = activeUrgent,
                activeEmergency = activeEmergency,
                activeBubbleHostId = activeBubbleHostId,
                activeUrgentUnread = activeUrgentUnread,
                activeEmergencyUnread = activeEmergencyUnread,
                channelOverride = channelId,
            )
            attachBubble = plan.attachBubble
            cancelBeforePostingId = plan.cancelBeforePostingId
            demoteToShadeWithoutBubbleId = plan.demoteToShadeWithoutBubbleId
        }

        val serverUrl = AppPrefs(context).serverUrl
        val fullUrl = UrlNormalizer.resolveTargetUrl(serverUrl, event.url)
        val displayName = event.conversationTitle.ifBlank { event.title }.take(60)
        val avatarIcon = BotAvatarRenderer.renderAdaptiveIcon(BotAvatarRenderer.specFor(event))
        val bodyText = formatBodyWithTime(event.body, sentTimeLabel)
        val eventIds = if (event.id > 0L) longArrayOf(event.id) else longArrayOf()

        val sender = Person.Builder()
            .setKey(shortcutId)
            .setName(displayName)
            .setIcon(avatarIcon)
            .setImportant(true)
            .build()

        val me = Person.Builder()
            .setKey("me")
            .setName("You")
            .build()

        // 1. Publish or refresh the bot's long-lived conversation shortcut (required by Android Bubbles).
        val shortcutIntent = Intent().setClassName(context, MainActivity.NOTICE_OPEN).apply {
            action = Intent.ACTION_VIEW
            flags = Intent.FLAG_ACTIVITY_SINGLE_TOP or Intent.FLAG_ACTIVITY_CLEAR_TOP
            putExtra(MainActivity.EXTRA_TARGET_URL, fullUrl)
            putExtra(MainActivity.EXTRA_CONVERSATION_ID, shortcutId)
        }
        val shortcut = ShortcutInfoCompat.Builder(context, shortcutId)
            .setShortLabel(displayName)
            .setLongLabel(displayName)
            .setIcon(avatarIcon)
            .setPerson(sender)
            .setLongLived(true)
            .setLocusId(LocusIdCompat(shortcutId))
            .setIntent(shortcutIntent)
            .build()
        ShortcutManagerCompat.pushDynamicShortcut(context, shortcut)

        // 2. Keep per-notification message lines for MessagingStyle (do not duplicate on silenceAlarm
        // or 8 AM repost) and ensure urgent/emergency notices keep their own text as the final entry.
        val noticeLevel = QuietWindow.classify(event)
        if (noticeLevel == AlertLevel.NORMAL && !preserveOnlyIfHostingBubble) {
            lastNormalEvents[notificationId] = event
        }
        val snapshot = if (!preserveOnlyIfHostingBubble || messageHistory.snapshot(notificationId).isEmpty()) {
            messageHistory.append(
                notificationId,
                BubblePolicy.BubbleMessageEntry(
                    text = bodyText,
                    timestampMs = nowMs,
                    senderName = displayName,
                    level = noticeLevel,
                    notificationId = notificationId,
                    eventId = event.id,
                ),
            )
        } else {
            messageHistory.snapshot(notificationId)
        }
        val styleMessages = BubblePolicy.messagesForStyle(
            history = snapshot,
            noticeLevel = noticeLevel,
            noticeBody = bodyText,
            noticeTimestampMs = nowMs,
            senderName = displayName,
            maxMessages = MAX_MESSAGES_PER_CONVERSATION,
        )

        // Leave conversationTitle unset for 1:1 conversations so Android uses the sender Person's
        // name without doubling it as "Bot Name: Bot Name".
        val messagingStyle = NotificationCompat.MessagingStyle(me)
            .setGroupConversation(false)
        for (rec in styleMessages) {
            messagingStyle.addMessage(rec.text, rec.timestampMs, sender)
        }

        val durableExtras = Bundle().apply {
            putLong(EXTRA_NOTIF_EVENT_ID, event.id)
            putString(EXTRA_NOTIF_CONVERSATION_ID, shortcutId)
        }

        val priority = when {
            isAlarm -> NotificationCompat.PRIORITY_MAX
            channelId == CHANNEL_URGENT_SILENT -> NotificationCompat.PRIORITY_DEFAULT
            else -> NotificationCompat.PRIORITY_HIGH
        }

        val builder = NotificationCompat.Builder(context, channelId)
            .setSmallIcon(R.drawable.ic_intelligence_notif)
            .setCategory(if (isAlarm) NotificationCompat.CATEGORY_ALARM else NotificationCompat.CATEGORY_MESSAGE)
            .setShortcutId(shortcutId)
            .setLocusId(LocusIdCompat(shortcutId))
            .setContentTitle(titleFor(event))
            .setContentText(bodyText)
            .setStyle(messagingStyle)
            .setContentIntent(openPendingIntent(serverUrl, event.url, shortcutId, notificationId, eventIds))
            .setDeleteIntent(dismissPendingIntent(shortcutId, notificationId, eventIds))
            .setAutoCancel(true)
            .setSilent(silent)
            .setPriority(priority)
            .addPerson(sender)
            .addExtras(durableExtras)

        if (isAlarm || channelId == CHANNEL_URGENT_SILENT) {
            builder.setVisibility(NotificationCompat.VISIBILITY_PUBLIC)
        }
        addActions(builder, serverUrl, event, eventIds, notificationId)

        if (attachBubble) {
            // The identifier keeps each bot's PendingIntents apart even if two request codes collide.
            val bubbleIntent = Intent(context, BubbleActivity::class.java).apply {
                action = Intent.ACTION_VIEW
                identifier = shortcutId
                putExtra(BubbleActivity.EXTRA_TARGET_URL, fullUrl)
                putExtra(BubbleActivity.EXTRA_CONVERSATION_ID, shortcutId)
            }
            val mutableFlag = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
                PendingIntent.FLAG_MUTABLE
            } else {
                0
            }
            val bubblePendingIntent = PendingIntent.getActivity(
                context,
                (shortcutId.hashCode() and 0x7fffffff) % 100_000 + BUBBLE_ACTIVITY_REQ_OFFSET,
                bubbleIntent,
                PendingIntent.FLAG_UPDATE_CURRENT or mutableFlag,
            )

            val dismissBubbleIntent = Intent(context, BubbleDismissReceiver::class.java).apply {
                action = BubbleDismissReceiver.ACTION_BUBBLE_DISMISSED
                identifier = shortcutId
                putExtra(BubbleDismissReceiver.EXTRA_CONVERSATION_ID, shortcutId)
            }
            val dismissBubblePendingIntent = PendingIntent.getBroadcast(
                context,
                (shortcutId.hashCode() and 0x7fffffff) % 100_000 + BUBBLE_DISMISS_REQ_OFFSET,
                dismissBubbleIntent,
                PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
            )

            val bubbleMetadata = NotificationCompat.BubbleMetadata.Builder(bubblePendingIntent, avatarIcon)
                .setDesiredHeight(BUBBLE_DESIRED_HEIGHT_DP)
                .setAutoExpandBubble(false)
                .setSuppressNotification(false)
                .setDeleteIntent(dismissBubblePendingIntent)
                .build()
            builder.setBubbleMetadata(bubbleMetadata)
        }

        if (!preserveOnlyIfHostingBubble) {
            clearNotificationState(notificationId)
        }
        cancelBeforePostingId?.let { oldId ->
            if (pendingBubbleHosts[shortcutId]?.notificationId == oldId) {
                pendingBubbleHosts.remove(shortcutId)
            }
            messageHistory.removeByNotificationId(oldId)
            lastNormalEvents.remove(oldId)
            clearNotificationState(oldId)
            NotificationManagerCompat.from(context).cancel(oldId)
        }
        demoteToShadeWithoutBubbleId?.let { oldNormalId ->
            demoteUnreadNormalBubbleToSilentShade(oldNormalId, shortcutId, serverUrl, sender, me)
        }
        show(notificationId, builder)

        if (attachBubble) {
            if (canConversationBubble(nm, channelId, shortcutId)) {
                pendingBubbleHosts[shortcutId] = BubblePolicy.PendingBubbleHost(
                    notificationId = notificationId,
                    postedAtMs = System.currentTimeMillis(),
                    isUrgent = BubblePolicy.isUrgent(event),
                )
            } else {
                pendingBubbleHosts.remove(shortcutId)
            }
        }
    }

    /**
     * When an urgent or emergency notice takes over the bot's single bubble from an unread
     * ordinary notice, strip the ordinary notice's bubble cleanly and immediately repost it
     * silently in the shade without bubble metadata so both unread texts stay visible and the
     * ordinary notice never sounds a second time.
     */
    @SuppressLint("MissingPermission")
    private fun demoteUnreadNormalBubbleToSilentShade(
        normalId: Int,
        shortcutId: String,
        serverUrl: String,
        sender: Person,
        me: Person,
    ) {
        if (pendingBubbleHosts[shortcutId]?.notificationId == normalId) {
            pendingBubbleHosts.remove(shortcutId)
        }
        clearNotificationState(normalId)
        // Cancel first to strip any live or in-flight FLAG_BUBBLE in FIFO order without clearing history.
        NotificationManagerCompat.from(context).cancel(normalId)

        val normalEvent = lastNormalEvents[normalId] ?: findPendingNormalEvent(shortcutId) ?: return
        val historyEntries = messageHistory.snapshot(normalId)
        val styleMessages = BubblePolicy.messagesForStyle(
            history = historyEntries,
            noticeLevel = AlertLevel.NORMAL,
            noticeBody = normalEvent.body,
            noticeTimestampMs = normalEvent.createdAtMs.takeIf { it > 0L } ?: System.currentTimeMillis(),
            senderName = sender.name?.toString().orEmpty(),
            maxMessages = MAX_MESSAGES_PER_CONVERSATION,
        )
        val messagingStyle = NotificationCompat.MessagingStyle(me)
            .setGroupConversation(false)
        for (rec in styleMessages) {
            messagingStyle.addMessage(rec.text, rec.timestampMs, sender)
        }
        val eventIds = if (normalEvent.id > 0L) longArrayOf(normalEvent.id) else longArrayOf()
        val durableExtras = Bundle().apply {
            putLong(EXTRA_NOTIF_EVENT_ID, normalEvent.id)
            putString(EXTRA_NOTIF_CONVERSATION_ID, shortcutId)
        }
        val builder = NotificationCompat.Builder(context, CHANNEL_CONVERSATIONS)
            .setSmallIcon(R.drawable.ic_intelligence_notif)
            .setCategory(NotificationCompat.CATEGORY_MESSAGE)
            .setShortcutId(shortcutId)
            .setLocusId(LocusIdCompat(shortcutId))
            .setContentTitle(titleFor(normalEvent))
            .setContentText(normalEvent.body)
            .setStyle(messagingStyle)
            .setContentIntent(openPendingIntent(serverUrl, normalEvent.url, shortcutId, normalId, eventIds))
            .setDeleteIntent(dismissPendingIntent(shortcutId, normalId, eventIds))
            .setAutoCancel(true)
            .setSilent(true)
            .setOnlyAlertOnce(true)
            .setPriority(NotificationCompat.PRIORITY_HIGH)
            .addPerson(sender)
            .addExtras(durableExtras)
        addActions(builder, serverUrl, normalEvent, eventIds, normalId)
        show(normalId, builder)
    }

    private fun findPendingNormalEvent(shortcutId: String): NotificationEvent? {
        val store = PendingNoticeStore(SharedPrefsKeyValueStore(context))
        return store.allPending()
            .filter { it.conversationId.take(64) == shortcutId && QuietWindow.classify(it.toEvent()) == AlertLevel.NORMAL }
            .maxByOrNull { it.eventId }
            ?.toEvent()
    }

    /** Sounds for [notificationId], unless its channel or the app's notifications are turned off. */
    private fun ring(notificationId: Int, channelId: String) {
        val nm = context.getSystemService(NotificationManager::class.java) ?: return
        val channel = nm.getNotificationChannel(channelId) ?: return
        if (channel.importance == NotificationManager.IMPORTANCE_NONE || !nm.areNotificationsEnabled()) return
        AlarmRinger.start(context, notificationId)
    }

    /** Posts a notice in the app's group, with the group's silent summary. */
    @SuppressLint("MissingPermission") // every caller has checked canPostNotifications
    private fun show(notificationId: Int, builder: NotificationCompat.Builder) {
        val nm = NotificationManagerCompat.from(context)
        val open = Intent().setClassName(context, MainActivity.NOTICE_OPEN).apply {
            flags = Intent.FLAG_ACTIVITY_SINGLE_TOP or Intent.FLAG_ACTIVITY_CLEAR_TOP
        }
        val summary = NotificationCompat.Builder(context, CHANNEL_CONVERSATIONS)
            .setSmallIcon(R.drawable.ic_intelligence_notif)
            .setContentTitle(context.getString(R.string.app_name))
            .setGroup(GROUP_NOTICES)
            .setGroupSummary(true)
            .setSilent(true)
            .setContentIntent(
                PendingIntent.getActivity(
                    context,
                    GROUP_SUMMARY_ID,
                    open,
                    PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
                ),
            )
        nm.notify(GROUP_SUMMARY_ID, summary.build())
        builder.setGroup(GROUP_NOTICES).setGroupAlertBehavior(NotificationCompat.GROUP_ALERT_CHILDREN)
        nm.notify(notificationId, builder.build())
    }

    /** Removes the group's summary once [goneId] was the last notice in it. */
    private fun dropSummaryAfter(goneId: Int) {
        val nm = context.getSystemService(NotificationManager::class.java) ?: return
        val left = nm.activeNotifications.any {
            it.notification.group == GROUP_NOTICES && it.id != GROUP_SUMMARY_ID && it.id != goneId
        }
        if (!left) nm.cancel(GROUP_SUMMARY_ID)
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
        val openIntent = Intent().setClassName(context, MainActivity.NOTICE_OPEN).apply {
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
        eventIds: LongArray,
        notificationId: Int,
    ) {
        event.actions.take(3).forEachIndexed { i, action ->
            builder.addAction(actionButton(serverUrl, event.url, action, event.conversationId, eventIds, notificationId, i))
        }
    }

    private fun actionButton(
        serverUrl: String,
        targetUrl: String,
        action: NotificationAction,
        conversationId: String,
        eventIds: LongArray,
        notificationId: Int,
        index: Int,
    ): NotificationCompat.Action {
        val actionIntent = Intent().setClassName(context, MainActivity.NOTICE_OPEN).apply {
            this.action = MainActivity.ACTION_NOTIFICATION_BUTTON
            flags = Intent.FLAG_ACTIVITY_SINGLE_TOP or Intent.FLAG_ACTIVITY_CLEAR_TOP
            putExtra(MainActivity.EXTRA_TARGET_URL, UrlNormalizer.resolveTargetUrl(serverUrl, targetUrl))
            putExtra(MainActivity.EXTRA_ACTION_URL, action.url)
            putExtra(MainActivity.EXTRA_NOTIFICATION_ID, notificationId)
            putExtra(MainActivity.EXTRA_CONVERSATION_ID, conversationId)
            putExtra(MainActivity.EXTRA_EVENT_IDS, eventIds)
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
        val conversationTitle: String,
        val kind: String,
        val title: String,
        val body: String,
        val rawBody: String,
        val url: String,
        val urgency: String,
        val alertLevel: String,
        val sentTimeLabel: String,
        val botEmoji: String,
        val avatarTone: Int?,
        val avatarShape: String,
        val avatarColor: String,
        val eventIds: LongArray,
        val actions: List<NotificationAction>,
    ) {
        fun toEvent(): NotificationEvent? {
            if (conversationId.isBlank() || url.isBlank()) return null
            return NotificationEvent(
                id = eventIds.firstOrNull() ?: 0L,
                kind = kind.ifBlank { "bot_alert" },
                conversationId = conversationId,
                conversationTitle = conversationTitle.ifBlank { title },
                title = title,
                body = rawBody.ifBlank { body },
                url = url,
                tag = conversationId,
                urgency = urgency.ifBlank { "urgent" },
                alertLevel = alertLevel,
                actions = actions,
                botEmoji = botEmoji,
                avatarTone = avatarTone,
                avatarShape = avatarShape,
                avatarColor = avatarColor,
            )
        }
    }

    private fun saveAlarmSnapshot(
        notificationId: Int,
        event: NotificationEvent,
        title: String,
        body: String,
        sentTimeLabel: String,
        eventIds: LongArray,
    ) {
        val obj = JSONObject().apply {
            put("conversationId", event.conversationId)
            put("conversationTitle", event.conversationTitle)
            put("kind", event.kind)
            put("title", title)
            put("body", body)
            put("rawBody", event.body)
            put("url", event.url)
            put("urgency", event.urgency)
            put("alertLevel", event.alertLevel)
            put("sentTimeLabel", sentTimeLabel)
            if (event.botEmoji.isNotEmpty()) put("botEmoji", event.botEmoji)
            if (event.avatarTone != null) put("avatarTone", event.avatarTone)
            if (event.avatarShape.isNotEmpty()) put("avatarShape", event.avatarShape)
            if (event.avatarColor.isNotEmpty()) put("avatarColor", event.avatarColor)
            val ids = JSONArray()
            for (id in eventIds) ids.put(id)
            put("eventIds", ids)
            if (event.actions.isNotEmpty()) {
                val acts = JSONArray()
                for (a in event.actions) {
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

    private fun saveSummaryAlarmSnapshot(
        notificationId: Int,
        title: String,
        body: String,
        targetUrl: String,
    ) {
        val obj = JSONObject().apply {
            put("conversationId", "")
            put("title", title)
            put("body", body)
            put("url", targetUrl)
            put("eventIds", JSONArray())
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
                conversationTitle = obj.optString("conversationTitle", ""),
                kind = obj.optString("kind", ""),
                title = obj.optString("title", ""),
                body = obj.optString("body", ""),
                rawBody = obj.optString("rawBody", ""),
                url = obj.optString("url", ""),
                urgency = obj.optString("urgency", "urgent"),
                alertLevel = obj.optString("alertLevel", ""),
                sentTimeLabel = obj.optString("sentTimeLabel", ""),
                botEmoji = obj.optString("botEmoji", ""),
                avatarTone = if (obj.has("avatarTone") && !obj.isNull("avatarTone")) {
                    obj.optInt("avatarTone", -1).takeIf { it >= 0 }
                } else {
                    null
                },
                avatarShape = obj.optString("avatarShape", ""),
                avatarColor = obj.optString("avatarColor", ""),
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
