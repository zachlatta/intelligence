package com.zachlatta.intelligence

import android.app.NotificationManager

/**
 * Pure routing and suppression policy for Android bot conversation bubbles.
 * Kept free of Android framework runtime calls so every rule can be verified in fast local unit tests.
 */
object BubblePolicy {

    data class ActiveBotNotification(
        val id: Int,
        val hasBubbleFlag: Boolean,
        val isDismissed: Boolean = false,
    )

    /**
     * Tracks a notification ID that this process just posted with bubble metadata while Android is
     * still asynchronously assigning [android.app.Notification.FLAG_BUBBLE] (for example, during
     * a burst of urgent + ordinary events in one stream wake or reconnect replay).
     */
    data class PendingBubbleHost(
        val notificationId: Int,
        val postedAtMs: Long,
        val isUrgent: Boolean,
    )

    /** Maximum time a just-posted notice still present in activeNotifications without FLAG_BUBBLE
     *  yet is treated as the pending bubble host while SystemUI promotes it. */
    const val PENDING_BUBBLE_FLAG_WINDOW_MS = 10_000L

    /** Maximum time a just-posted notice not yet visible in activeNotifications (Binder async
     *  enqueue lag during back-to-back burst delivery) is treated as the pending bubble host. */
    const val PENDING_BUBBLE_IN_FLIGHT_WINDOW_MS = 2_000L

    data class BotNoticePlan(
        val suppress: Boolean,
        val postNotificationId: Int,
        val channelId: String,
        val attachBubble: Boolean,
        val cancelBeforePostingId: Int? = null,
        val demoteToShadeWithoutBubbleId: Int? = null,
    )

    data class BubbleMessageEntry(
        val text: String,
        val timestampMs: Long,
        val senderName: String,
        val level: AlertLevel = AlertLevel.NORMAL,
        val notificationId: Int = 0,
        val eventId: Long = 0L,
    )

    /**
     * Per-notification message history for bot MessagingStyle notifications.
     *
     * Keyed by notificationId and tagged with eventId so that:
     * - Opening, swiping away, reading in an open bubble, or reading elsewhere clears ONLY the
     *   read notice's lines (sibling unread notices of the same bot keep theirs).
     * - Re-posting a silent overnight notice as an 8 AM alarm keeps its lines without duplicating.
     * - Demoting an unread ordinary bubble to a silent shade notice keeps its lines.
     */
    class BubbleMessageHistory(private val maxPerNotice: Int = 10) {
        private val byNotificationId = mutableMapOf<Int, ArrayDeque<BubbleMessageEntry>>()

        @Synchronized
        fun append(notificationId: Int, entry: BubbleMessageEntry): List<BubbleMessageEntry> {
            val deque = byNotificationId.getOrPut(notificationId) { ArrayDeque() }
            if (entry.eventId > 0L) {
                deque.removeAll { it.eventId == entry.eventId }
            }
            deque.addLast(entry)
            while (deque.size > maxPerNotice) {
                deque.removeFirst()
            }
            return deque.toList()
        }

        @Synchronized
        fun snapshot(notificationId: Int): List<BubbleMessageEntry> =
            byNotificationId[notificationId]?.toList().orEmpty()

        @Synchronized
        fun removeByNotificationId(notificationId: Int) {
            byNotificationId.remove(notificationId)
        }

        @Synchronized
        fun removeByEventIds(eventIds: Set<Long>) {
            if (eventIds.isEmpty()) return
            val iter = byNotificationId.entries.iterator()
            while (iter.hasNext()) {
                val deque = iter.next().value
                deque.removeAll { it.eventId > 0L && it.eventId in eventIds }
                if (deque.isEmpty()) {
                    iter.remove()
                }
            }
        }

        @Synchronized
        fun clearAll() {
            byNotificationId.clear()
        }
    }

    /**
     * Selects the ordered messages to show in a bot notification's MessagingStyle.
     *
     * Android uses the LAST message in MessagingStyle as the notification's collapsed visible
     * text (`android.text`). For an urgent or emergency notice (including when silencing an active
     * alarm after 25 s or silently reposting after an update), lower-priority messages must never
     * overwrite or hide the urgent/emergency notice's own text: we keep only entries at or above
     * [noticeLevel] and ensure [noticeBody] is the final entry without duplicating it.
     */
    fun messagesForStyle(
        history: List<BubbleMessageEntry>,
        noticeLevel: AlertLevel,
        noticeBody: String,
        noticeTimestampMs: Long,
        senderName: String,
        maxMessages: Int = 10,
    ): List<BubbleMessageEntry> {
        val filtered = when (noticeLevel) {
            AlertLevel.NORMAL -> history
            AlertLevel.URGENT -> history.filter { it.level != AlertLevel.NORMAL }
            AlertLevel.EMERGENCY -> history.filter { it.level == AlertLevel.EMERGENCY }
        }.toMutableList()

        val trimmedBody = noticeBody.trim()
        if (trimmedBody.isNotEmpty()) {
            val existingIdx = filtered.indexOfLast { it.text.trim() == trimmedBody }
            if (existingIdx >= 0) {
                val entry = filtered.removeAt(existingIdx)
                filtered.add(entry)
            } else {
                filtered.add(
                    BubbleMessageEntry(
                        text = noticeBody,
                        timestampMs = noticeTimestampMs,
                        senderName = senderName,
                        level = noticeLevel,
                    ),
                )
            }
        }
        return if (filtered.size > maxMessages) filtered.takeLast(maxMessages) else filtered
    }

    fun isBotConversation(event: NotificationEvent): Boolean {
        val conv = event.conversationId.trim()
        if (conv.startsWith("bot-") && conv.length > 4) return true
        val urlConv = UrlNormalizer.conversationIdFromUrl(event.url)
        return urlConv != null && urlConv.startsWith("bot-")
    }

    fun isBotShortcutId(shortcutId: String): Boolean =
        shortcutId.startsWith("bot-") && shortcutId.length > 4

    /**
     * Returns true for leftover shortcuts from earlier versions (e.g. Grimm or workflow shortcuts)
     * that should be pruned on startup, while keeping all active bot conversation shortcuts and the
     * static launcher Settings shortcut.
     */
    fun isLegacyShortcutId(shortcutId: String): Boolean {
        if (shortcutId == "settings") return false
        return !isBotShortcutId(shortcutId)
    }

    fun isEmergency(event: NotificationEvent): Boolean =
        event.alertLevel.equals("emergency", ignoreCase = true) ||
            event.urgency.equals("emergency", ignoreCase = true)

    fun isUrgent(event: NotificationEvent): Boolean =
        isEmergency(event) || event.urgency.equals("urgent", ignoreCase = true)

    fun shouldSuppressForVisibility(event: NotificationEvent, isVisible: Boolean): Boolean =
        isVisible && !isEmergency(event)

    /**
     * Returns true when Android settings currently allow bubbles for this bot conversation.
     * Used when evaluating a just-posted [PendingBubbleHost] so disabled bubbles never treat
     * a non-bubbling notice as an active bubble host.
     *
     * Note on Android's [android.app.NotificationChannel.canBubble]: newly created channels have
     * `mAllowBubbles = -1` (DEFAULT_ALLOW_BUBBLE), for which `canBubble()` returns `false` even
     * when the app's bubble preference is [NotificationManager.BUBBLE_PREFERENCE_ALL] and Android
     * bubbles every conversation. Therefore under `BUBBLE_PREFERENCE_ALL` we return `true` whenever
     * system bubbles are enabled, under `BUBBLE_PREFERENCE_SELECTED` we require a conversation-
     * specific channel with `canBubble() == true`, and under `BUBBLE_PREFERENCE_NONE` we return
     * `false`.
     */
    fun canConversationBubble(
        sdkInt: Int,
        bubblesEnabledSystem: Boolean,
        bubblePreference: Int,
        conversationChannelCanBubble: Boolean?,
    ): Boolean {
        if (sdkInt >= 31 && !bubblesEnabledSystem) return false
        return when (bubblePreference) {
            NotificationManager.BUBBLE_PREFERENCE_ALL -> true
            NotificationManager.BUBBLE_PREFERENCE_SELECTED -> conversationChannelCanBubble == true
            else -> false
        }
    }

    /**
     * Returns true when [pendingHost] should still be treated as the live bubble host while
     * Android finishes asynchronously promoting it to [android.app.Notification.FLAG_BUBBLE].
     * Ignored when bubbles are disabled, when the notification is marked dismissed, or once the
     * promotion window elapses.
     */
    fun isPendingBubbleHostActive(
        pendingHost: PendingBubbleHost?,
        activeNotifications: List<ActiveBotNotification>,
        bubblesAllowed: Boolean,
        nowMs: Long,
    ): Boolean {
        if (!bubblesAllowed || pendingHost == null) return false
        val ageMs = nowMs - pendingHost.postedAtMs
        if (ageMs < 0L) return false
        val matching = activeNotifications.firstOrNull { it.id == pendingHost.notificationId }
        if (matching != null) {
            if (matching.isDismissed) return false
            if (matching.hasBubbleFlag) return true
            return ageMs <= PENDING_BUBBLE_FLAG_WINDOW_MS
        }
        return ageMs <= PENDING_BUBBLE_IN_FLIGHT_WINDOW_MS
    }

    /**
     * Identifies which active notification ID (if any) is currently hosting a live Android bubble
     * for this bot.
     *
     * Only notifications with Android's [android.app.Notification.FLAG_BUBBLE] set and NOT marked
     * dismissed qualify, plus an active, non-dismissed [pendingBubbleHost] just posted by this
     * process when bubbles are enabled (covering back-to-back burst arrivals before Android sets
     * `FLAG_BUBBLE`). We intentionally do NOT inspect `bubbleMetadata != null`, because
     * notifications still carry `bubbleMetadata` both when bubbles are turned off in Android
     * settings AND when a user dismisses a bubble while leaving its shade notice behind.
     */
    fun detectActiveBubbleHost(
        activeNotifications: List<ActiveBotNotification>,
        normalId: Int,
        urgentId: Int,
        emergencyId: Int,
        pendingBubbleHost: PendingBubbleHost? = null,
        bubblesAllowed: Boolean = false,
        nowMs: Long = 0L,
    ): Int? {
        val liveIds = activeNotifications
            .filter { it.hasBubbleFlag && !it.isDismissed }
            .map { it.id }
            .toMutableSet()
        if (pendingBubbleHost != null &&
            isPendingBubbleHostActive(pendingBubbleHost, activeNotifications, bubblesAllowed, nowMs)
        ) {
            liveIds.add(pendingBubbleHost.notificationId)
        }
        return when {
            emergencyId in liveIds -> emergencyId
            urgentId in liveIds -> urgentId
            normalId in liveIds -> normalId
            else -> null
        }
    }

    /**
     * Decides how to post a bot notification so that:
     * 1. Each bot has at most ONE floating bubble at a time (all urgency levels share the bot's
     *    conversation shortcut and bubble).
     * 2. An ordinary message NEVER replaces, cancels, silences, or hides an UNREAD urgent or
     *    emergency notification: it posts to its own notification ID on
     *    [ConversationNotifier.CHANNEL_CONVERSATIONS], and skips attaching a second bubble while the
     *    unread urgent/emergency notification owns the live bubble. Once an urgent/emergency notice
     *    HAS been read inside its bubble and collapsed, a later ordinary message takes over the
     *    single bubble cleanly so new replies show on it.
     * 3. An urgent message NEVER replaces, cancels, silences, or hides an UNREAD emergency notice.
     * 4. When nothing is actually bubbling (e.g. bubbles are off in Android or the bubble was
     *    dismissed), no other notice is ever canceled: ordinary, urgent, and emergency stay
     *    separate in the shade.
     * 5. When the bot's chat is already visible on screen (in MainActivity or an expanded
     *    BubbleActivity), ordinary and urgent notices are suppressed, while emergency notices
     *    bypass suppression cleanly (and never spawn a second bubble while the bot's bubble is open).
     */
    fun planBotNotification(
        event: NotificationEvent,
        isVisibleInMain: Boolean,
        isVisibleInBubble: Boolean,
        activeNormal: Boolean,
        activeUrgent: Boolean,
        activeEmergency: Boolean,
        activeBubbleHostId: Int?,
        activeUrgentUnread: Boolean = activeUrgent,
        activeEmergencyUnread: Boolean = activeEmergency,
        channelOverride: String? = null,
    ): BotNoticePlan {
        val convId = event.conversationId.take(64)
        val emergency = isEmergency(event)
        val urgent = isUrgent(event)
        val normalId = ConversationNotifier.notificationIdFor(convId, AlertLevel.NORMAL)
        val urgentId = ConversationNotifier.notificationIdFor(convId, AlertLevel.URGENT)
        val emergencyId = ConversationNotifier.notificationIdFor(convId, AlertLevel.EMERGENCY)

        val postId = when {
            emergency -> emergencyId
            urgent -> urgentId
            else -> normalId
        }
        val channelId = channelOverride ?: when {
            emergency -> ConversationNotifier.CHANNEL_EMERGENCY_ALARM
            urgent -> ConversationNotifier.CHANNEL_URGENT_ALARM
            else -> ConversationNotifier.CHANNEL_CONVERSATIONS
        }

        val visible = isVisibleInMain || isVisibleInBubble
        if (shouldSuppressForVisibility(event, visible)) {
            return BotNoticePlan(
                suppress = true,
                postNotificationId = postId,
                channelId = channelId,
                attachBubble = false,
                cancelBeforePostingId = null,
            )
        }

        // Emergency: always posts/sounds even if the chat is visible. Keep attaching bubble
        // metadata if this exact emergencyId is already hosting the open bubble (otherwise Android
        // strips FLAG_BUBBLE and closes the open bubble), while never spawning a duplicate bubble
        // when a different notification ID is hosting the open bubble. When taking over the bubble
        // from an unread ordinary notice, demote the ordinary notice silently to the shade without
        // a bubble so both unread texts stay visible.
        if (emergency) {
            val sameHostAsOpenBubble = isVisibleInBubble && activeBubbleHostId == emergencyId
            val canAttachBubble = sameHostAsOpenBubble ||
                (!isVisibleInBubble &&
                    (activeBubbleHostId == null || activeBubbleHostId == emergencyId || activeBubbleHostId == normalId))
            val demoteNormal = if (!isVisibleInBubble && activeBubbleHostId == normalId && activeNormal) normalId else null
            return BotNoticePlan(
                suppress = false,
                postNotificationId = postId,
                channelId = channelId,
                attachBubble = canAttachBubble,
                cancelBeforePostingId = null,
                demoteToShadeWithoutBubbleId = demoteNormal,
            )
        }

        // Urgent (non-emergency): takes over the bot's single bubble ONLY if normalId is actually
        // hosting a live bubble (never touches normalId when bubbles are off or dismissed), and
        // demotes normalId silently to the shade without a bubble so both unread texts remain visible.
        if (urgent) {
            val emergencyHoldsBubble = activeEmergency && activeBubbleHostId == emergencyId
            val attachBubble = !emergencyHoldsBubble &&
                (activeBubbleHostId == null || activeBubbleHostId == urgentId || activeBubbleHostId == normalId)
            val demoteNormal = if (attachBubble && activeBubbleHostId == normalId && activeNormal) normalId else null
            return BotNoticePlan(
                suppress = false,
                postNotificationId = postId,
                channelId = channelId,
                attachBubble = attachBubble,
                cancelBeforePostingId = null,
                demoteToShadeWithoutBubbleId = demoteNormal,
            )
        }

        // Ordinary message: NEVER touches, cancels, silences, or replaces an UNREAD urgent/emergency notice.
        val unreadHigherHoldsBubble = (activeUrgentUnread && activeBubbleHostId == urgentId) ||
            (activeEmergencyUnread && activeBubbleHostId == emergencyId)
        if (unreadHigherHoldsBubble) {
            return BotNoticePlan(
                suppress = false,
                postNotificationId = postId,
                channelId = channelId,
                attachBubble = false,
                cancelBeforePostingId = null,
            )
        }

        // If an already-READ urgent/emergency notice is still holding the collapsed bubble, replace
        // that read host with the new ordinary bubble so the new message shows on the bubble.
        val replaceReadHost = when {
            activeUrgent && !activeUrgentUnread && activeBubbleHostId == urgentId -> urgentId
            activeEmergency && !activeEmergencyUnread && activeBubbleHostId == emergencyId -> emergencyId
            else -> null
        }
        return BotNoticePlan(
            suppress = false,
            postNotificationId = postId,
            channelId = channelId,
            attachBubble = true,
            cancelBeforePostingId = replaceReadHost,
        )
    }

    /**
     * Produces one plain-language status line for SettingsActivity explaining whether Android
     * needs a tap from the user to allow bot chat bubbles.
     */
    fun describeBubbleSettings(
        sdkInt: Int,
        bubblesEnabledSystem: Boolean,
        bubblePreference: Int,
    ): String {
        if (sdkInt >= 31 && !bubblesEnabledSystem) {
            return "Bubbles are off in Android settings — tap to turn on"
        }
        return when (bubblePreference) {
            NotificationManager.BUBBLE_PREFERENCE_ALL ->
                "Bubbles are enabled for all conversations — tap to manage"
            NotificationManager.BUBBLE_PREFERENCE_SELECTED ->
                "Only selected chats bubble — tap to allow all in Android settings"
            else -> "Bubbles are off for this app — tap to allow in Android settings"
        }
    }
}
