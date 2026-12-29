package com.zachlatta.intelligence

import java.time.Duration
import java.time.Instant
import java.time.ZoneId

/**
 * Abstraction for posting, silencing, and cancelling Android notifications.
 */
interface NotificationSink {
    fun postNormal(
        notificationId: Int,
        channelId: String,
        event: NotificationEvent,
        silent: Boolean = false,
    )

    fun postSilentUrgent(
        notificationId: Int,
        channelId: String,
        event: NotificationEvent,
        sentTimeLabel: String = "",
    )

    fun postAlarm(
        notificationId: Int,
        channelId: String,
        event: NotificationEvent,
        sentTimeLabel: String = "",
    )

    fun postSummaryAlarm(
        notificationId: Int,
        channelId: String,
        title: String,
        lines: List<String>,
        targetUrl: String,
    )

    /**
     * Stops the insistent alarm sound/vibration for [notificationId] while keeping the notice
     * visible silently in the shade. Does nothing when that notice is not sounding.
     */
    fun silenceAlarm(notificationId: Int)

    /** Since when [notificationId] can be heard, by the phone's uptime in ms, or null when it does not sound. */
    fun soundingSince(notificationId: Int): Long? = null

    /**
     * Shows the notice of an alarm that sounds again, without touching the sound: Android took it from the
     * shade for a tap or swipe that came before the sound and so did not stop it.
     */
    fun showSounding(notificationId: Int, channelId: String, event: NotificationEvent) {}

    /** Cancels [notificationId] completely (also stops any active alarm sound/vibration). */
    fun cancel(notificationId: Int)

    /**
     * Stops any alarm and cancels [notificationId], EXCEPT if [notificationId] is currently
     * hosting the live expanded bubble for a bot chat on screen (so Android does not close the
     * bubble while the user is reading in it).
     */
    fun cancelKeepingOpenBubble(notificationId: Int) = cancel(notificationId)

    /**
     * Cancels [notificationId] only so Android replaces it on an alarm channel (e.g. 8 AM promotion
     * of an overnight silent urgent notice). Not a read/dismiss: keeps message history intact.
     */
    fun cancelForRepost(notificationId: Int) = cancel(notificationId)

    /** Drops stored message-history lines for [eventIds] that were read elsewhere. */
    fun forgetReadEvents(eventIds: Set<Long>) {}

    /** The user removed [notificationId] from the shade: ends what the app itself still does for it. */
    fun dismissed(notificationId: Int)
}

/**
 * Abstraction for scheduling/cancelling exact alarms (morning 8 AM wake, 25 s alarm stop, and
 * short late-delivery replay batch flush). The morning wake is also the wake at the end of the owner's
 * quiet time: there is one, at the time notices sound again.
 */
interface AlarmScheduler {
    fun scheduleMorningWake(triggerAt: Instant)
    fun cancelMorningWake()
    fun scheduleSilenceTimeout(notificationId: Int, triggerAt: Instant)
    fun cancelSilenceTimeout(notificationId: Int)
    fun scheduleLateBatchFlush(delayMs: Long)
}

/** What [AlertCoordinator.endQuietForEarly] left: the urgent notices still unread, and when they will sound, if ever. */
data class EndedQuiet(val unreadUrgent: Int, val soundsAt: Instant?)

/**
 * Coordinates day/night routing, emergency alerts, alarm timeouts, 8 AM morning summary,
 * late-delivery coalescing, read-elsewhere sync, and silent restore after app update/reboot.
 *
 * All clock, time zone, storage, visibility, and Android notification calls are injected so every
 * edge case can be tested deterministically with a controlled clock.
 */
class AlertCoordinator(
    private val store: PendingNoticeStore,
    private val sink: NotificationSink,
    private val scheduler: AlarmScheduler,
    private val nowProvider: () -> Instant,
    private val zoneProvider: () -> ZoneId,
    private val quietHoursProvider: () -> Pair<Int, Int>,
    private val quietFor: QuietFor,
    private val isConversationVisible: (conversationId: String, url: String) -> Boolean,
    private val summaryTargetUrl: () -> String = { if (BuildConfig.BOTS_ONLY) "/bots" else "/" },
) {
    private val lateBatch = mutableListOf<PendingNotice>()

    /** The notices read on any device. The server sends the past week's on every connect. */
    private val readElsewhere = mutableSetOf<Long>()

    /**
     * The latest emergency that was sounded under each notification id. [store] keeps a limited number of
     * notices and may drop one that still sounds. The sound lives no longer than this process either.
     */
    private val emergencies = mutableMapOf<Int, PendingNotice>()

    @Synchronized
    fun onNotificationEvent(event: NotificationEvent) {
        if (store.isClosed(event.id)) return
        val level = QuietWindow.classify(event)
        val now = nowProvider()
        val isLate = event.createdAtMs > 0L &&
            (now.toEpochMilli() - event.createdAtMs) >= QuietWindow.LATE_DELIVERY_THRESHOLD_MS

        // Sent while the phone was offline and read on another device since: nothing left to show.
        if (level != AlertLevel.EMERGENCY && event.id in readElsewhere) {
            return
        }
        val zone = zoneProvider()

        // Emergency notices are shown and sound even when that chat is on screen.
        if (level != AlertLevel.EMERGENCY && isConversationVisible(event.conversationId, event.url)) {
            return
        }

        // Repeats of the same urgent/emergency alert do not ring again.
        if (level != AlertLevel.NORMAL && store.hasAlerted(event, level)) {
            return
        }
        // Nor does an ordinary notice that the stream delivers again.
        if (level == AlertLevel.NORMAL && store.wasShown(event)) {
            return
        }

        when (level) {
            AlertLevel.EMERGENCY -> {
                val id = ConversationNotifier.notificationIdFor(event.conversationId, level)
                store.recordAlerted(event, AlertLevel.EMERGENCY)
                val pending = toPending(event, now, awaitingMorning = false)
                store.upsert(pending)
                emergencies[id] = pending
                sink.postAlarm(
                    notificationId = id,
                    channelId = ConversationNotifier.CHANNEL_EMERGENCY_ALARM,
                    event = event,
                )
                scheduler.scheduleSilenceTimeout(id, now.plusMillis(QuietWindow.ALARM_DURATION_MS))
            }

            AlertLevel.URGENT -> {
                val soundsAt = soundsAgainAt(now)
                if (soundsAt != null) {
                    val id = ConversationNotifier.notificationIdFor(event.conversationId, AlertLevel.URGENT)
                    store.upsert(toPending(event, now, awaitingMorning = true))
                    sink.postSilentUrgent(
                        notificationId = id,
                        channelId = ConversationNotifier.CHANNEL_URGENT_SILENT,
                        event = event,
                        sentTimeLabel = QuietWindow.formatSentTime(event.createdAtMs, zone),
                    )
                    scheduler.scheduleMorningWake(soundsAt)
                    return
                }

                // Daytime urgent: check for late delivery (after offline).
                if (isLate) {
                    val pending = toPending(event, now, awaitingMorning = false)
                    store.upsert(pending)
                    if (lateBatch.none { it.eventId > 0L && it.eventId == pending.eventId }) {
                        lateBatch.add(pending)
                    }
                    scheduler.scheduleLateBatchFlush(QuietWindow.LATE_BATCH_WINDOW_MS)
                    return
                }

                val id = ConversationNotifier.notificationIdFor(event.conversationId, AlertLevel.URGENT)
                store.recordAlerted(event, AlertLevel.URGENT)
                store.upsert(toPending(event, now, awaitingMorning = false))
                sink.postAlarm(
                    notificationId = id,
                    channelId = ConversationNotifier.CHANNEL_URGENT_ALARM,
                    event = event,
                )
                scheduler.scheduleSilenceTimeout(id, now.plusMillis(QuietWindow.ALARM_DURATION_MS))
            }

            AlertLevel.NORMAL -> {
                val id = ConversationNotifier.notificationIdFor(event.conversationId, AlertLevel.NORMAL)
                store.upsert(toPending(event, now, awaitingMorning = false))
                sink.postNormal(
                    notificationId = id,
                    channelId = ConversationNotifier.CHANNEL_CONVERSATIONS,
                    event = event,
                    // Only an emergency sounds at night, whatever the phone's own settings are.
                    silent = soundsAgainAt(now) != null,
                )
            }
        }
    }

    /**
     * Flushes any late urgent notices queued during an offline reconnect burst: sounds ONCE for all
     * of them together, with the local time each was sent.
     */
    @Synchronized
    fun flushLateBatch() {
        if (lateBatch.isEmpty()) return
        val now = nowProvider()
        val zone = zoneProvider()

        val batch = lateBatch
            .filterNot { store.isDismissed(it.eventId) || store.hasAlerted(it.toEvent(), AlertLevel.URGENT) }
            .sortedBy { it.effectiveTimeMs() }
        lateBatch.clear()
        if (batch.isEmpty()) return

        // If it became quiet before the flush fired, defer silently until that ends instead.
        val soundsAt = soundsAgainAt(now)
        if (soundsAt != null) {
            for (n in batch) {
                store.upsert(n.copy(awaitingMorningAlarm = true))
                sink.postSilentUrgent(
                    notificationId = ConversationNotifier.notificationIdFor(n.conversationId, AlertLevel.URGENT),
                    channelId = ConversationNotifier.CHANNEL_URGENT_SILENT,
                    event = n.toEvent(),
                    sentTimeLabel = QuietWindow.formatSentTime(n.effectiveTimeMs(), zone),
                )
            }
            scheduler.scheduleMorningWake(soundsAt)
            return
        }

        for (n in batch) {
            store.recordAlerted(n.toEvent(), AlertLevel.URGENT)
        }

        if (batch.size == 1) {
            val single = batch.first()
            val id = ConversationNotifier.notificationIdFor(single.conversationId, AlertLevel.URGENT)
            val sentLabel = QuietWindow.formatSentTime(single.effectiveTimeMs(), zone)
            sink.postAlarm(
                notificationId = id,
                channelId = ConversationNotifier.CHANNEL_URGENT_ALARM,
                event = single.toEvent(),
                sentTimeLabel = sentLabel,
            )
            scheduler.scheduleSilenceTimeout(id, now.plusMillis(QuietWindow.ALARM_DURATION_MS))
        } else {
            val lines = batch.map { n ->
                val sent = QuietWindow.formatSentTime(n.effectiveTimeMs(), zone)
                val title = ConversationNotifier.titleFor(n.toEvent())
                if (sent.isNotEmpty()) "$sent — $title" else title
            }
            // Keep each individual notice visible silently too.
            for (n in batch) {
                sink.postSilentUrgent(
                    notificationId = ConversationNotifier.notificationIdFor(n.conversationId, AlertLevel.URGENT),
                    channelId = ConversationNotifier.CHANNEL_URGENT_SILENT,
                    event = n.toEvent(),
                    sentTimeLabel = QuietWindow.formatSentTime(n.effectiveTimeMs(), zone),
                )
            }
            val id = ConversationNotifier.LATE_URGENT_NOTIFICATION_ID
            sink.postSummaryAlarm(
                notificationId = id,
                channelId = ConversationNotifier.CHANNEL_URGENT_ALARM,
                title = "${batch.size} urgent notices while offline",
                lines = lines,
                targetUrl = summaryTargetUrl(),
            )
            scheduler.scheduleSilenceTimeout(id, now.plusMillis(QuietWindow.ALARM_DURATION_MS))
        }
    }

    /**
     * Called when the wake alarm at the end of the night (default 8:00 AM) or of the owner's quiet time
     * fires, or when a time zone change moves the phone out of quiet hours while urgent notices wait.
     */
    @Synchronized
    fun onMorningAlarmFired() {
        val now = nowProvider()
        val zone = zoneProvider()

        val waiting = store.awaitingMorningNotices()
        if (waiting.isEmpty()) {
            scheduler.cancelMorningWake()
            return
        }

        // Guard against firing early (e.g. phone moved westward into an earlier time zone, or its clock
        // was set forward during the owner's quiet time).
        val soundsAt = soundsAgainAt(now)
        if (soundsAt != null) {
            scheduler.scheduleMorningWake(soundsAt)
            return
        }

        val cleared = store.markAllAwaitingMorningCleared()
        if (cleared.isEmpty()) {
            scheduler.cancelMorningWake()
            return
        }
        for (n in cleared) {
            store.recordAlerted(n.toEvent(), AlertLevel.URGENT)
        }

        if (cleared.size == 1) {
            val single = cleared.first()
            val id = ConversationNotifier.notificationIdFor(single.conversationId, AlertLevel.URGENT)
            // Cancel the silent placeholder first so Android triggers a fresh alarm on the alarm channel.
            // Not a read: keep message history intact.
            sink.cancelForRepost(id)
            sink.postAlarm(
                notificationId = id,
                channelId = ConversationNotifier.CHANNEL_URGENT_ALARM,
                event = single.toEvent(),
                sentTimeLabel = QuietWindow.formatSentTime(single.effectiveTimeMs(), zone),
            )
            scheduler.scheduleSilenceTimeout(id, now.plusMillis(QuietWindow.ALARM_DURATION_MS))
        } else {
            val lines = cleared.map { n ->
                val sent = QuietWindow.formatSentTime(n.effectiveTimeMs(), zone)
                val title = ConversationNotifier.titleFor(n.toEvent())
                if (sent.isNotEmpty()) "$sent — $title" else title
            }
            val id = ConversationNotifier.MORNING_URGENT_NOTIFICATION_ID
            sink.postSummaryAlarm(
                notificationId = id,
                channelId = ConversationNotifier.CHANNEL_URGENT_ALARM,
                title = "${cleared.size} unread urgent notices from ${if (cleared.any(::cameAtNight)) "overnight" else "quiet time"}",
                lines = lines,
                targetUrl = summaryTargetUrl(),
            )
            scheduler.scheduleSilenceTimeout(id, now.plusMillis(QuietWindow.ALARM_DURATION_MS))
        }
        scheduler.cancelMorningWake()
    }

    @Synchronized
    fun onSilenceTimeout(notificationId: Int) {
        emergencies.remove(notificationId)
        scheduler.cancelSilenceTimeout(notificationId)
        sink.silenceAlarm(notificationId)
    }

    @Synchronized
    fun onNotificationOpened(
        conversationId: String?,
        notificationId: Int,
        eventIds: Set<Long> = emptySet(),
        openedAt: Long = Long.MAX_VALUE,
    ) {
        if (!showStillSounding(notificationId, openedAt) && notificationId >= 0) cancelId(notificationId)
        dismiss(eventIds, openedAt)
        if (!conversationId.isNullOrBlank()) {
            clearConversation(conversationId, openedAt)
            cancelAllIdsForConversation(conversationId, openedAt)
        }
        silenceSummaries()
        if (store.awaitingMorningNotices().isEmpty()) {
            scheduler.cancelMorningWake()
        }
    }

    /**
     * Called when the user swipes [notificationId] away. Only what that notification showed counts as
     * dismissed: another notice of the same bot, such as an urgent one waiting for morning, stays.
     */
    @Synchronized
    fun onNotificationSwiped(
        conversationId: String?,
        notificationId: Int,
        eventIds: Set<Long> = emptySet(),
        swipedAt: Long = Long.MAX_VALUE,
    ) {
        val soundsOn = showStillSounding(notificationId, swipedAt)
        if (notificationId >= 0 && !soundsOn) {
            emergencies.remove(notificationId)
            scheduler.cancelSilenceTimeout(notificationId)
            sink.dismissed(notificationId)
        }
        dismiss(eventIds, swipedAt)
        if (!conversationId.isNullOrBlank() && !soundsOn) {
            val removed = store.removeByNotificationId(conversationId, notificationId)
            store.recordDismissed(removed.map { it.eventId })
        }
        if (notificationId == ConversationNotifier.notificationIdFor(conversationId.orEmpty(), AlertLevel.URGENT)) {
            silenceSummaries()
        }
        if (store.awaitingMorningNotices().isEmpty()) {
            scheduler.cancelMorningWake()
        }
    }

    /**
     * Called when the app shows a chat or run. [conversationId] comes from the page's URL, which has
     * a bot's slug where the server's conversation ids have its id, so notices match by URL too.
     *
     * [openedAt] is when a person brought it to the front ([ChatOpening], the phone's uptime in ms),
     * null when it is shown for any other reason. An emergency that sounds goes on unless they did so since it began.
     */
    @Synchronized
    fun onConversationVisible(conversationId: String, openedAt: Long? = null) {
        if (conversationId.isBlank()) return
        if (clearConversation(conversationId, openedAt)) silenceSummaries()
        cancelAllIdsForConversation(conversationId, openedAt)
        if (store.awaitingMorningNotices().isEmpty()) {
            scheduler.cancelMorningWake()
        }
    }

    /**
     * Called when an expanded bot bubble shows a chat. Clears pending notices and stops any active
     * alarm for that bot while keeping the open bubble's own host notification alive so Android
     * does not close the bubble while the user is reading in it. [openedAt] is as for
     * [onConversationVisible]: an emergency that sounds stops only when a person opened the bubble.
     */
    @Synchronized
    fun onBubbleVisible(conversationId: String, openedAt: Long? = null) {
        if (conversationId.isBlank()) return
        val removed = removeOf(conversationId, openedAt)
        val convIds = (removed.map { it.conversationId } + conversationId).distinct()
        for (cid in convIds) {
            for (level in AlertLevel.entries) {
                val id = ConversationNotifier.notificationIdFor(cid, level)
                if (soundsOn(id, openedAt)) continue
                emergencies.remove(id)
                scheduler.cancelSilenceTimeout(id)
                sink.cancelKeepingOpenBubble(id)
            }
        }
        if (removed.isNotEmpty()) silenceSummaries()
        if (store.awaitingMorningNotices().isEmpty()) {
            scheduler.cancelMorningWake()
        }
    }

    /**
     * Called when the server tells the phone that the notices [eventIds] of [conversationId] were read
     * on another device. Clears those and cancels the 8 AM alarm if none remain; the bot's notices in
     * chats that were not read stay. Emergency notices stay until they are opened or swiped away on the
     * phone: a chat left open on a screen reads each message as it arrives, also when no one is looking.
     */
    @Synchronized
    fun onConversationReadElsewhere(conversationId: String, eventIds: Set<Long>) {
        readElsewhere.addAll(eventIds)
        clearEvents(conversationId, eventIds, settled = false)
    }

    /** Settlement ends even an emergency. Remember it if the original event arrives later. */
    @Synchronized
    fun onCardClosed(conversationId: String, eventIds: Set<Long>) {
        store.recordClosed(eventIds)
        clearEvents(conversationId, eventIds, settled = true)
    }

    private fun clearEvents(conversationId: String, eventIds: Set<Long>, settled: Boolean) {
        sink.forgetReadEvents(eventIds)
        lateBatch.removeAll { it.eventId in eventIds }
        val removed = if (settled) store.removeByEventIds(eventIds) else store.removeRead(eventIds)
        if (removed.isNotEmpty()) {
            if (!settled) store.recordDismissed(removed.map { it.eventId })
            val left = store.allPending().filter { it.conversationId == conversationId }
            for ((level, gone) in removed.groupBy { QuietWindow.classify(it.toEvent()) }) {
                val id = ConversationNotifier.notificationIdFor(conversationId, level)
                val shown = left.filter { QuietWindow.classify(it.toEvent()) == level }.maxByOrNull { it.eventId }
                if (shown == null) {
                    cancelId(id)
                } else if (gone.any { it.eventId > shown.eventId }) {
                    // One notification shows a bot's latest notice of a level, and that one is read.
                    onSilenceTimeout(id)
                    repostSilently(shown, zoneProvider())
                }
            }
            if (!settled || store.allPending().none { QuietWindow.classify(it.toEvent()) == AlertLevel.URGENT }) {
                silenceSummaries()
            }
        }
        if (store.awaitingMorningNotices().isEmpty()) {
            scheduler.cancelMorningWake()
        }
    }

    /**
     * Re-evaluates the wake schedule after a time zone change, clock change, or quiet-hours settings
     * edit.
     */
    @Synchronized
    fun onTimezoneOrSettingsChanged() {
        quietFor.rebase(nowProvider())
        rescheduleWake()
    }

    /** When the quiet time the owner started ends, or null when none runs. */
    fun quietUntil(): Instant? = quietFor.until(nowProvider())

    /**
     * The owner chose "Quiet for [hours]". An urgent notice that sounds right now stops (it has been
     * heard); an emergency goes on. Those that wait for the end of the night wait for the later end.
     */
    @Synchronized
    fun startQuietFor(hours: Int) {
        val now = nowProvider()
        quietFor.start(now, Duration.ofHours(hours.toLong()), since = quietSince(now))
        store.allPending()
            .filter { QuietWindow.classify(it.toEvent()) == AlertLevel.URGENT }
            .map { ConversationNotifier.notificationIdFor(it.conversationId, AlertLevel.URGENT) }
            .distinct()
            .forEach(::onSilenceTimeout)
        silenceSummaries()
        rescheduleWake()
    }

    /**
     * The owner ended the quiet time by hand. The phone is in their hand, so nothing sounds, now or
     * later: the urgent notices that came meanwhile stay unread in the shade and the app says how many.
     * At night they still wait for the morning, as all do. They are not recorded as alerted, because
     * they never sounded: the same words sent again do sound.
     */
    @Synchronized
    fun endQuietForEarly(): EndedQuiet {
        val now = nowProvider()
        quietFor.end(now)
        val soundsAt = soundsAgainAt(now)
        if (soundsAt != null) {
            rescheduleWake()
            val waiting = store.awaitingMorningNotices().size
            return EndedQuiet(waiting, soundsAt.takeIf { waiting > 0 })
        }
        scheduler.cancelMorningWake()
        return EndedQuiet(store.markAllAwaitingMorningCleared().size, null)
    }

    /** Sets the wake alarm for the urgent notices that wait, or sounds for them when it is time. */
    private fun rescheduleWake() {
        if (store.awaitingMorningNotices().isEmpty()) {
            scheduler.cancelMorningWake()
            return
        }
        val soundsAt = soundsAgainAt(nowProvider())
        if (soundsAt == null) {
            onMorningAlarmFired()
        } else {
            scheduler.scheduleMorningWake(soundsAt)
        }
    }

    /** When notices sound again, or null when it is not quiet now. */
    private fun soundsAgainAt(now: Instant): Instant? {
        val (quietStart, quietEnd) = quietHoursProvider()
        return QuietWindow.soundsAgainAt(now, zoneProvider(), quietStart, quietEnd, quietFor.until(now))
    }

    /**
     * Since when it is quiet without a break, or [now] when it is not. The night and the owner's quiet
     * time are one where they meet, as they are for [soundsAgainAt].
     */
    private fun quietSince(now: Instant): Instant {
        val (quietStart, quietEnd) = quietHoursProvider()
        val zone = zoneProvider()
        val from = quietFor.since(now) ?: now
        if (!QuietWindow.isQuiet(from, zone, quietStart, quietEnd)) return from
        val night = QuietWindow.quietStart(from, zone, quietStart)
        return quietFor.endedSince(night) ?: night
    }

    private fun cameAtNight(n: PendingNotice): Boolean {
        val (quietStart, quietEnd) = quietHoursProvider()
        return QuietWindow.isQuiet(Instant.ofEpochMilli(n.receivedAtMs), zoneProvider(), quietStart, quietEnd)
    }

    /**
     * Restores all waiting unread notices silently after a reboot or app update, and re-schedules
     * (or fires, if morning has already arrived) the morning wake alarm.
     */
    @Synchronized
    fun onBootOrAppUpdate() {
        val zone = zoneProvider()
        quietFor.rebase(nowProvider())
        for (n in store.allPending()) {
            repostSilently(n, zone)
        }
        rescheduleWake()
    }

    /**
     * Handles a server `unread_replay` event after an app update (including upgrades from v3, which
     * had no local [PendingNoticeStore]): shows the unread notice silently without ringing. An urgent one
     * sounds when it is no longer quiet, but only if it was sent since that quiet time began or its send
     * time is unknown.
     */
    @Synchronized
    fun onUnreadReplayEvent(event: NotificationEvent) {
        if (store.isClosed(event.id) || store.isDismissed(event.id) || store.containsEventId(event.id)) return
        val now = nowProvider()
        val zone = zoneProvider()
        val mayWait = QuietWindow.classify(event) == AlertLevel.URGENT &&
            (event.createdAtMs <= 0L || event.createdAtMs >= quietSince(now).toEpochMilli())
        val soundsAt = if (mayWait) soundsAgainAt(now) else null
        val pending = toPending(event, now, awaitingMorning = soundsAt != null)
        store.upsert(pending)
        repostSilently(pending, zone)
        if (soundsAt != null) {
            scheduler.scheduleMorningWake(soundsAt)
        }
    }

    private fun repostSilently(n: PendingNotice, zone: ZoneId) {
        val ev = n.toEvent()
        val level = QuietWindow.classify(ev)
        val id = ConversationNotifier.notificationIdFor(n.conversationId, level)
        when (level) {
            AlertLevel.NORMAL -> sink.postNormal(
                notificationId = id,
                channelId = ConversationNotifier.CHANNEL_CONVERSATIONS,
                event = ev,
                silent = true,
            )
            AlertLevel.URGENT, AlertLevel.EMERGENCY -> sink.postSilentUrgent(
                notificationId = id,
                channelId = ConversationNotifier.CHANNEL_URGENT_SILENT,
                event = ev,
                sentTimeLabel = QuietWindow.formatSentTime(n.effectiveTimeMs(), zone),
            )
        }
    }

    /**
     * Whether [notificationId] is an emergency that sounds and goes on: what a person did, at [openedAt]
     * (null: nothing), was before it could be heard. The two may cross, as notices arrive on a thread of
     * their own.
     */
    private fun soundsOn(notificationId: Int, openedAt: Long?): Boolean {
        if (notificationId !in emergencies) return false
        val since = sink.soundingSince(notificationId) ?: return false
        return openedAt == null || openedAt < since
    }

    /**
     * For a tap on or swipe of [notificationId] itself, at [at]: whether it [soundsOn]. Then its notice,
     * which Android took from the shade, is shown again: a phone must not sound with nothing to stop it by.
     */
    private fun showStillSounding(notificationId: Int, at: Long): Boolean {
        if (!soundsOn(notificationId, at)) return false
        sink.showSounding(
            notificationId = notificationId,
            channelId = ConversationNotifier.CHANNEL_EMERGENCY_ALARM,
            event = emergencies.getValue(notificationId).toEvent(),
        )
        return true
    }

    /** Drops [eventIds], which a person opened or swiped away at [at], but not an emergency that [soundsOn]. */
    private fun dismiss(eventIds: Set<Long>, at: Long) {
        val gone = eventIds - emergencies.filterKeys { soundsOn(it, at) }.values.map { it.eventId }.toSet()
        store.recordDismissed(gone)
        store.removeByEventIds(gone)
        lateBatch.removeAll { it.eventId in gone }
    }

    /** Drops the notices of [conversationId] but an emergency that [soundsOn]; what it dropped, and stopped. */
    private fun removeOf(conversationId: String, openedAt: Long?): List<PendingNotice> {
        val stored = store.removeByConversation(conversationId) { soundsOn(notificationIdOf(it), openedAt) }
        val sounding = emergencies.values.filter { it.isOf(conversationId) && !soundsOn(notificationIdOf(it), openedAt) }
        val removed = (stored + sounding).distinctBy { it.eventId to it.conversationId }
        store.recordDismissed(removed.map { it.eventId })
        lateBatch.removeAll { it.isOf(conversationId) }
        return removed
    }

    private fun notificationIdOf(n: PendingNotice): Int =
        ConversationNotifier.notificationIdFor(n.conversationId, QuietWindow.classify(n.toEvent()))

    /**
     * Drops and cancels every notice of [conversationId] but an emergency that [soundsOn]; reports whether
     * there were any.
     */
    private fun clearConversation(conversationId: String, openedAt: Long?): Boolean {
        val removed = removeOf(conversationId, openedAt)
        removed.map { it.conversationId }.distinct().forEach { cancelAllIdsForConversation(it, openedAt) }
        return removed.isNotEmpty()
    }

    private fun cancelAllIdsForConversation(conversationId: String, openedAt: Long?) {
        for (level in AlertLevel.entries) {
            val id = ConversationNotifier.notificationIdFor(conversationId, level)
            if (!soundsOn(id, openedAt)) cancelId(id)
        }
    }

    private fun cancelId(notificationId: Int) {
        emergencies.remove(notificationId)
        scheduler.cancelSilenceTimeout(notificationId)
        sink.cancel(notificationId)
    }

    /** Someone is looking at one of the notices, so the sound for all of them together stops too. */
    private fun silenceSummaries() {
        for (id in SUMMARY_IDS) {
            onSilenceTimeout(id)
        }
    }

    private fun toPending(event: NotificationEvent, now: Instant, awaitingMorning: Boolean): PendingNotice =
        PendingNotice(
            eventId = event.id,
            kind = event.kind,
            conversationId = event.conversationId,
            conversationTitle = event.conversationTitle,
            title = event.title,
            body = event.body,
            url = event.url,
            tag = event.tag,
            urgency = event.urgency,
            alertLevel = event.alertLevel,
            createdAtMs = event.createdAtMs,
            receivedAtMs = now.toEpochMilli(),
            awaitingMorningAlarm = awaitingMorning,
            actions = event.actions,
            botEmoji = event.botEmoji,
            avatarTone = event.avatarTone,
            avatarShape = event.avatarShape,
            avatarColor = event.avatarColor,
        )

    private companion object {
        val SUMMARY_IDS = listOf(
            ConversationNotifier.MORNING_URGENT_NOTIFICATION_ID,
            ConversationNotifier.LATE_URGENT_NOTIFICATION_ID,
        )
    }
}
