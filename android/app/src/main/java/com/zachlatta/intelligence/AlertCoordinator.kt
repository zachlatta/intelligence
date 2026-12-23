package com.zachlatta.intelligence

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
        eventIds: Set<Long>,
    )

    /**
     * Stops the insistent alarm sound/vibration for [notificationId] while keeping the notice
     * visible silently in the shade.
     */
    fun silenceAlarm(notificationId: Int)

    /** Cancels [notificationId] completely (also stops any active alarm sound/vibration). */
    fun cancel(notificationId: Int)
}

/**
 * Abstraction for scheduling/cancelling exact alarms (morning 8 AM wake, 25 s alarm stop, and
 * short late-delivery replay batch flush).
 */
interface AlarmScheduler {
    fun scheduleMorningWake(triggerAt: Instant)
    fun cancelMorningWake()
    fun scheduleSilenceTimeout(notificationId: Int, triggerAt: Instant)
    fun cancelSilenceTimeout(notificationId: Int)
    fun scheduleLateBatchFlush(delayMs: Long)
}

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
    private val isConversationVisible: (conversationId: String, url: String) -> Boolean,
    private val summaryTargetUrl: () -> String = { if (BuildConfig.BOTS_ONLY) "/bots" else "/" },
) {
    private val lateBatch = mutableListOf<PendingNotice>()

    @Synchronized
    fun onNotificationEvent(event: NotificationEvent) {
        val level = QuietWindow.classify(event)
        val now = nowProvider()
        val zone = zoneProvider()
        val (quietStart, quietEnd) = quietHoursProvider()

        // Emergency notices are shown and sound even when that chat is on screen.
        if (level != AlertLevel.EMERGENCY && isConversationVisible(event.conversationId, event.url)) {
            return
        }

        // Repeats of the same urgent/emergency alert do not ring again.
        if (level != AlertLevel.NORMAL && store.hasAlerted(event, level)) {
            return
        }

        when (level) {
            AlertLevel.EMERGENCY -> {
                val id = ConversationNotifier.notificationIdFor(event.conversationId, level)
                store.recordAlerted(event, AlertLevel.EMERGENCY)
                store.upsert(toPending(event, now, awaitingMorning = false))
                sink.postAlarm(
                    notificationId = id,
                    channelId = ConversationNotifier.CHANNEL_EMERGENCY_ALARM,
                    event = event,
                )
                scheduler.scheduleSilenceTimeout(id, now.plusMillis(QuietWindow.ALARM_DURATION_MS))
            }

            AlertLevel.URGENT -> {
                val quiet = QuietWindow.isQuiet(now, zone, quietStart, quietEnd)
                if (quiet) {
                    val id = ConversationNotifier.notificationIdFor(event.conversationId, AlertLevel.URGENT)
                    store.upsert(toPending(event, now, awaitingMorning = true))
                    sink.postSilentUrgent(
                        notificationId = id,
                        channelId = ConversationNotifier.CHANNEL_URGENT_SILENT,
                        event = event,
                        sentTimeLabel = QuietWindow.formatSentTime(event.createdAtMs, zone),
                    )
                    scheduler.scheduleMorningWake(QuietWindow.nextQuietEnd(now, zone, quietEnd))
                    return
                }

                // Daytime urgent: check for late delivery (after offline).
                val isLate = event.createdAtMs > 0L &&
                    (now.toEpochMilli() - event.createdAtMs) >= QuietWindow.LATE_DELIVERY_THRESHOLD_MS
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
                    silent = false,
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
        val (quietStart, quietEnd) = quietHoursProvider()

        val batch = lateBatch
            .filterNot { store.isDismissed(it.eventId) || store.hasAlerted(it.toEvent(), AlertLevel.URGENT) }
            .sortedBy { it.effectiveTimeMs() }
        lateBatch.clear()
        if (batch.isEmpty()) return

        // If quiet hours started before the flush fired, defer silently until morning instead.
        if (QuietWindow.isQuiet(now, zone, quietStart, quietEnd)) {
            for (n in batch) {
                store.upsert(n.copy(awaitingMorningAlarm = true))
                sink.postSilentUrgent(
                    notificationId = ConversationNotifier.notificationIdFor(n.conversationId, AlertLevel.URGENT),
                    channelId = ConversationNotifier.CHANNEL_URGENT_SILENT,
                    event = n.toEvent(),
                    sentTimeLabel = QuietWindow.formatSentTime(n.effectiveTimeMs(), zone),
                )
            }
            scheduler.scheduleMorningWake(QuietWindow.nextQuietEnd(now, zone, quietEnd))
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
                eventIds = batch.map { it.eventId }.filter { it > 0L }.toSet(),
            )
            scheduler.scheduleSilenceTimeout(id, now.plusMillis(QuietWindow.ALARM_DURATION_MS))
        }
    }

    /**
     * Called when the morning wake alarm (default 8:00 AM) fires, or when a time zone change moves
     * the phone out of quiet hours while overnight urgent notices are waiting.
     */
    @Synchronized
    fun onMorningAlarmFired() {
        val now = nowProvider()
        val zone = zoneProvider()
        val (quietStart, quietEnd) = quietHoursProvider()

        val waiting = store.awaitingMorningNotices()
        if (waiting.isEmpty()) {
            scheduler.cancelMorningWake()
            return
        }

        // Guard against firing early (e.g. phone moved westward into an earlier time zone).
        if (QuietWindow.isQuiet(now, zone, quietStart, quietEnd)) {
            scheduler.scheduleMorningWake(QuietWindow.nextQuietEnd(now, zone, quietEnd))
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
            sink.cancel(id)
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
                title = "${cleared.size} unread urgent notices from overnight",
                lines = lines,
                targetUrl = summaryTargetUrl(),
                eventIds = cleared.map { it.eventId }.filter { it > 0L }.toSet(),
            )
            scheduler.scheduleSilenceTimeout(id, now.plusMillis(QuietWindow.ALARM_DURATION_MS))
        }
        scheduler.cancelMorningWake()
    }

    @Synchronized
    fun onSilenceTimeout(notificationId: Int) {
        scheduler.cancelSilenceTimeout(notificationId)
        sink.silenceAlarm(notificationId)
    }

    @Synchronized
    fun onNotificationOpened(conversationId: String?, notificationId: Int, eventIds: Set<Long> = emptySet()) {
        if (notificationId >= 0) {
            scheduler.cancelSilenceTimeout(notificationId)
            sink.cancel(notificationId)
        }
        if (eventIds.isNotEmpty()) {
            store.recordDismissed(eventIds)
            store.removeByEventIds(eventIds)
            lateBatch.removeAll { it.eventId in eventIds }
        }
        if (!conversationId.isNullOrBlank()) {
            val removed = store.removeByConversation(conversationId, includeEmergency = true)
            store.recordDismissed(removed.map { it.eventId })
            lateBatch.removeAll { it.conversationId == conversationId }
            cancelAllIdsForConversation(conversationId)
        }
        if (store.awaitingMorningNotices().isEmpty()) {
            scheduler.cancelMorningWake()
        }
    }

    @Synchronized
    fun onNotificationSwiped(conversationId: String?, notificationId: Int, eventIds: Set<Long> = emptySet()) {
        if (notificationId >= 0) {
            scheduler.cancelSilenceTimeout(notificationId)
        }
        if (eventIds.isNotEmpty()) {
            store.recordDismissed(eventIds)
            store.removeByEventIds(eventIds)
            lateBatch.removeAll { it.eventId in eventIds }
        }
        if (!conversationId.isNullOrBlank()) {
            val removed = store.removeByConversation(conversationId, includeEmergency = true)
            store.recordDismissed(removed.map { it.eventId })
            lateBatch.removeAll { it.conversationId == conversationId }
        }
        if (store.awaitingMorningNotices().isEmpty()) {
            scheduler.cancelMorningWake()
        }
    }

    @Synchronized
    fun onConversationVisible(conversationId: String) {
        if (conversationId.isBlank()) return
        val removed = store.removeByConversation(conversationId, includeEmergency = true)
        if (removed.isNotEmpty()) {
            store.recordDismissed(removed.map { it.eventId })
        }
        lateBatch.removeAll { it.conversationId == conversationId }
        cancelAllIdsForConversation(conversationId)
        if (store.awaitingMorningNotices().isEmpty()) {
            scheduler.cancelMorningWake()
        }
    }

    /**
     * Called when the server tells the phone that [conversationId] was read on another device at
     * [readAtMs] (server clock). Clears any pending notices for that conversation created at or
     * before [readAtMs] and cancels the 8 AM alarm if none remain.
     */
    @Synchronized
    fun onConversationReadElsewhere(conversationId: String, readAtMs: Long) {
        if (conversationId.isBlank()) return
        val removed = store.removeByConversation(
            conversationId = conversationId,
            upToCreatedAtMs = readAtMs,
            includeEmergency = true,
        )
        lateBatch.removeAll { it.conversationId == conversationId && it.effectiveTimeMs() <= readAtMs }
        if (removed.isNotEmpty()) {
            store.recordDismissed(removed.map { it.eventId })
            val stillHas = store.allPending().any { it.conversationId == conversationId }
            if (!stillHas) {
                cancelAllIdsForConversation(conversationId)
            }
        }
        if (store.awaitingMorningNotices().isEmpty()) {
            scheduler.cancelMorningWake()
        }
    }

    /**
     * Re-evaluates the 8 AM wake schedule after a time zone change, clock change, or quiet-hours
     * settings edit.
     */
    @Synchronized
    fun onTimezoneOrSettingsChanged() {
        val waiting = store.awaitingMorningNotices()
        if (waiting.isEmpty()) {
            scheduler.cancelMorningWake()
            return
        }
        val now = nowProvider()
        val zone = zoneProvider()
        val (quietStart, quietEnd) = quietHoursProvider()
        if (!QuietWindow.isQuiet(now, zone, quietStart, quietEnd)) {
            onMorningAlarmFired()
        } else {
            scheduler.scheduleMorningWake(QuietWindow.nextQuietEnd(now, zone, quietEnd))
        }
    }

    /**
     * Restores all waiting unread notices silently after a reboot or app update, and re-schedules
     * (or fires, if morning has already arrived) the morning wake alarm.
     */
    @Synchronized
    fun onBootOrAppUpdate() {
        val now = nowProvider()
        val zone = zoneProvider()
        val (quietStart, quietEnd) = quietHoursProvider()

        for (n in store.allPending()) {
            repostSilently(n, zone)
        }
        val waiting = store.awaitingMorningNotices()
        if (waiting.isEmpty()) {
            scheduler.cancelMorningWake()
        } else if (!QuietWindow.isQuiet(now, zone, quietStart, quietEnd)) {
            onMorningAlarmFired()
        } else {
            scheduler.scheduleMorningWake(QuietWindow.nextQuietEnd(now, zone, quietEnd))
        }
    }

    /**
     * Handles a server `unread_replay` event after an app update (including upgrades from v3, which
     * had no local [PendingNoticeStore]): shows the unread notice silently without ringing.
     */
    @Synchronized
    fun onUnreadReplayEvent(event: NotificationEvent) {
        if (store.isDismissed(event.id) || store.containsEventId(event.id)) return
        val now = nowProvider()
        val zone = zoneProvider()
        val (quietStart, quietEnd) = quietHoursProvider()
        val level = QuietWindow.classify(event)
        val awaitingMorning = level == AlertLevel.URGENT && QuietWindow.isQuiet(now, zone, quietStart, quietEnd)
        val pending = toPending(event, now, awaitingMorning = awaitingMorning)
        store.upsert(pending)
        repostSilently(pending, zone)
        if (awaitingMorning) {
            scheduler.scheduleMorningWake(QuietWindow.nextQuietEnd(now, zone, quietEnd))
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

    private fun cancelAllIdsForConversation(conversationId: String) {
        for (level in AlertLevel.entries) {
            val id = ConversationNotifier.notificationIdFor(conversationId, level)
            scheduler.cancelSilenceTimeout(id)
            sink.cancel(id)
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
        )
}
