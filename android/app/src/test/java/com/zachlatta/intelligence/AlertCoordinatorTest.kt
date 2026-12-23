package com.zachlatta.intelligence

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.time.Instant
import java.time.LocalDateTime
import java.time.ZoneId
import java.time.ZonedDateTime

/**
 * Controlled-clock tests covering every scenario in proof item (b):
 * - urgent and emergency levels by day and by night
 * - quiet-hours edges (10:59 PM, 11:00 PM, 7:59 AM, 8:00 AM)
 * - time zone change during the night in both directions (eastward and westward)
 * - daylight-saving nights (both spring-forward and fall-back)
 * - 8:00 AM with one unread, several unread, and none (opened, swiped, or read on another device)
 * - phone restart and app update during the night (and v3->v4 unread replay)
 * - repeat suppression, 25 s alarm timeout, emergency while chat on screen, and late delivery batching
 */
class AlertCoordinatorTest {

    private class InMemoryKV : KeyValueStore {
        val data = mutableMapOf<String, String>()
        override fun getString(key: String): String? = data[key]
        override fun putString(key: String, value: String) {
            data[key] = value
        }
    }

    private data class Posted(
        val kind: String, // "normal", "silent_urgent", "alarm", "summary_alarm"
        val id: Int,
        val channelId: String,
        val title: String,
        val body: String,
        val silent: Boolean,
    )

    private class FakeSink : NotificationSink {
        val posts = mutableListOf<Posted>()
        val silenced = mutableListOf<Int>()
        val cancelled = mutableListOf<Int>()
        val swipedAway = mutableListOf<Int>()

        override fun postNormal(notificationId: Int, channelId: String, event: NotificationEvent, silent: Boolean) {
            posts.add(Posted("normal", notificationId, channelId, event.title, event.body, silent))
        }

        override fun postSilentUrgent(notificationId: Int, channelId: String, event: NotificationEvent, sentTimeLabel: String) {
            val body = if (sentTimeLabel.isNotBlank()) "Sent $sentTimeLabel — ${event.body}" else event.body
            posts.add(Posted("silent_urgent", notificationId, channelId, event.title, body, true))
        }

        override fun postAlarm(notificationId: Int, channelId: String, event: NotificationEvent, sentTimeLabel: String) {
            val body = if (sentTimeLabel.isNotBlank()) "Sent $sentTimeLabel — ${event.body}" else event.body
            posts.add(Posted("alarm", notificationId, channelId, event.title, body, false))
        }

        override fun postSummaryAlarm(
            notificationId: Int,
            channelId: String,
            title: String,
            lines: List<String>,
            targetUrl: String,
        ) {
            posts.add(Posted("summary_alarm", notificationId, channelId, title, lines.joinToString("\n"), false))
        }

        override fun silenceAlarm(notificationId: Int) {
            silenced.add(notificationId)
        }

        override fun cancel(notificationId: Int) {
            cancelled.add(notificationId)
        }

        override fun dismissed(notificationId: Int) {
            swipedAway.add(notificationId)
        }

        fun alarmPosts(): List<Posted> = posts.filter { it.kind == "alarm" || it.kind == "summary_alarm" }
    }

    private class FakeScheduler : AlarmScheduler {
        var morningWakeAt: Instant? = null
        var morningCancelCount = 0
        val silenceTimers = mutableMapOf<Int, Instant>()
        var lateBatchDelayMs: Long? = null

        override fun scheduleMorningWake(triggerAt: Instant) {
            morningWakeAt = triggerAt
        }

        override fun cancelMorningWake() {
            morningWakeAt = null
            morningCancelCount++
        }

        override fun scheduleSilenceTimeout(notificationId: Int, triggerAt: Instant) {
            silenceTimers[notificationId] = triggerAt
        }

        override fun cancelSilenceTimeout(notificationId: Int) {
            silenceTimers.remove(notificationId)
        }

        override fun scheduleLateBatchFlush(delayMs: Long) {
            lateBatchDelayMs = delayMs
        }
    }

    private class Harness(
        initialZone: ZoneId = ZoneId.of("America/Los_Angeles"),
        initialLocal: LocalDateTime = LocalDateTime.of(2026, 12, 23, 14, 0),
        var quietStart: Int = QuietWindow.DEFAULT_START_MINUTES,
        var quietEnd: Int = QuietWindow.DEFAULT_END_MINUTES,
    ) {
        val kv = InMemoryKV()
        val store = PendingNoticeStore(kv)
        val sink = FakeSink()
        val scheduler = FakeScheduler()
        var zone: ZoneId = initialZone
        var now: Instant = ZonedDateTime.of(initialLocal, initialZone).toInstant()
        val visibleConversations = mutableSetOf<String>()

        var coordinator = newCoordinator()

        fun newCoordinator(): AlertCoordinator = AlertCoordinator(
            store = PendingNoticeStore(kv),
            sink = sink,
            scheduler = scheduler,
            nowProvider = { now },
            zoneProvider = { zone },
            quietHoursProvider = { quietStart to quietEnd },
            isConversationVisible = { convId, url ->
                convId in visibleConversations ||
                    (UrlNormalizer.conversationIdFromUrl(url)?.let { it in visibleConversations } == true)
            },
            summaryTargetUrl = { "/bots" },
        )

        fun setLocal(year: Int, month: Int, day: Int, hour: Int, minute: Int, z: ZoneId = zone) {
            zone = z
            now = ZonedDateTime.of(year, month, day, hour, minute, 0, 0, z).toInstant()
        }

        fun urgentEvent(id: Long, conv: String = "bot-1", title: String = "Chief: Alert", body: String = "Need you", createdAtMs: Long = now.toEpochMilli()) =
            NotificationEvent(
                id = id, kind = "bot_alert", conversationId = conv, conversationTitle = "Chief",
                title = title, body = body, url = "/bots/$conv", tag = conv,
                urgency = "urgent", alertLevel = "", createdAtMs = createdAtMs,
            )

        fun emergencyEvent(id: Long, conv: String = "bot-1", title: String = "Chief: Guest locked out", body: String = "Keypad dead", createdAtMs: Long = now.toEpochMilli()) =
            NotificationEvent(
                id = id, kind = "bot_alert", conversationId = conv, conversationTitle = "Chief",
                title = title, body = body, url = "/bots/$conv", tag = conv,
                urgency = "urgent", alertLevel = "emergency", createdAtMs = createdAtMs,
            )

        fun normalEvent(id: Long, conv: String = "bot-1", title: String = "Chief", body: String = "Summary ready") =
            NotificationEvent(
                id = id, kind = "bot_reply", conversationId = conv, conversationTitle = "Chief",
                title = title, body = body, url = "/bots/$conv", tag = conv,
                urgency = "normal", alertLevel = "", createdAtMs = now.toEpochMilli(),
            )
    }

    @Test
    fun quietWindowEdges1059pm1100pm759am800am() {
        val la = ZoneId.of("America/Los_Angeles")
        fun at(h: Int, m: Int) = ZonedDateTime.of(2026, 12, 23, h, m, 0, 0, la).toInstant()

        assertFalse("10:59 PM is day", QuietWindow.isQuiet(at(22, 59), la))
        assertTrue("11:00 PM is night", QuietWindow.isQuiet(at(23, 0), la))
        assertTrue("7:59 AM is night", QuietWindow.isQuiet(at(7, 59), la))
        assertFalse("8:00 AM is day", QuietWindow.isQuiet(at(8, 0), la))
    }

    @Test
    fun bothLevelsByDayAndByNightIncludingEdges() {
        val h = Harness()

        // 10:59 PM (day edge): urgent rings alarm for 25 s.
        h.setLocal(2026, 12, 23, 22, 59)
        h.coordinator.onNotificationEvent(h.urgentEvent(1))
        assertEquals(1, h.sink.alarmPosts().size)
        assertEquals(ConversationNotifier.CHANNEL_URGENT_ALARM, h.sink.alarmPosts()[0].channelId)
        val urgentId = h.sink.alarmPosts()[0].id
        assertEquals(h.now.plusMillis(QuietWindow.ALARM_DURATION_MS), h.scheduler.silenceTimers[urgentId])
        // After 25 s timeout, alarm is silenced while notice stays visible.
        h.coordinator.onSilenceTimeout(urgentId)
        assertEquals(listOf(urgentId), h.sink.silenced)
        assertFalse(h.scheduler.silenceTimers.containsKey(urgentId))

        // 11:00 PM (night edge): urgent is silent and schedules 8:00 AM wake.
        h.sink.posts.clear()
        h.setLocal(2026, 12, 23, 23, 0)
        h.coordinator.onNotificationEvent(h.urgentEvent(2, conv = "bot-2"))
        assertEquals(0, h.sink.alarmPosts().size)
        assertEquals(1, h.sink.posts.size)
        assertEquals(ConversationNotifier.CHANNEL_URGENT_SILENT, h.sink.posts[0].channelId)
        assertTrue(h.sink.posts[0].silent)
        assertEquals(
            ZonedDateTime.of(2026, 12, 24, 8, 0, 0, 0, h.zone).toInstant(),
            h.scheduler.morningWakeAt,
        )

        // 2:30 AM (night): emergency STILL sounds immediately on emergency channel, even if chat is visible!
        h.sink.posts.clear()
        h.visibleConversations.add("bot-3")
        h.setLocal(2026, 12, 24, 2, 30)
        h.coordinator.onNotificationEvent(h.emergencyEvent(3, conv = "bot-3"))
        assertEquals(1, h.sink.alarmPosts().size)
        assertEquals(ConversationNotifier.CHANNEL_EMERGENCY_ALARM, h.sink.alarmPosts()[0].channelId)

        // 7:59 AM (night edge): urgent is still silent.
        h.sink.posts.clear()
        h.setLocal(2026, 12, 24, 7, 59)
        h.coordinator.onNotificationEvent(h.urgentEvent(4, conv = "bot-4"))
        assertEquals(0, h.sink.alarmPosts().size)
        assertEquals(ConversationNotifier.CHANNEL_URGENT_SILENT, h.sink.posts[0].channelId)

        // 8:00 AM (day edge): urgent rings immediately.
        h.sink.posts.clear()
        h.setLocal(2026, 12, 24, 8, 0)
        h.coordinator.onNotificationEvent(h.urgentEvent(5, conv = "bot-5"))
        assertEquals(1, h.sink.alarmPosts().size)
        assertEquals(ConversationNotifier.CHANNEL_URGENT_ALARM, h.sink.alarmPosts()[0].channelId)
    }

    @Test
    fun aNoticeBelowUrgentNeverSoundsLikeAnAlarmByDayOrNight() {
        for (hour in listOf(14, 2)) {
            for (u in listOf("normal", "low", "", "high", "critical", "alarm")) {
                val h = Harness(initialLocal = LocalDateTime.of(2026, 12, 24, hour, 0))
                h.coordinator.onNotificationEvent(h.normalEvent(1).copy(urgency = u))
                assertEquals("urgency=$u at $hour", listOf(ConversationNotifier.CHANNEL_CONVERSATIONS), h.sink.posts.map { it.channelId })
                assertEquals("urgency=$u at $hour", 0, h.sink.alarmPosts().size)
            }
        }
    }

    @Test
    fun aFailedRunWhoseRetryWasTappedDoesNotComeBackAfterARestart() {
        val h = Harness()
        val run = "workflow-r1"
        h.coordinator.onNotificationEvent(h.normalEvent(1, conv = run).copy(kind = "workflow_failed", url = "/workflow-runs/r1"))
        // The button's tap names the notice, as a tap on the notice does.
        h.coordinator.onNotificationOpened(run, ConversationNotifier.notificationIdFor(run), setOf(1))
        h.sink.posts.clear()
        h.coordinator = h.newCoordinator()
        h.coordinator.onBootOrAppUpdate()
        assertTrue(h.sink.posts.isEmpty())
    }

    @Test
    fun timezoneChangeDuringNightInBothDirections() {
        // Direction 1 (westward: NY -> LA). At 6:00 AM EST, urgent arrives silently, scheduled for 8:00 AM EST (13:00Z).
        val ny = ZoneId.of("America/New_York")
        val la = ZoneId.of("America/Los_Angeles")
        val west = Harness(initialZone = ny, initialLocal = LocalDateTime.of(2026, 12, 24, 6, 0))
        west.coordinator.onNotificationEvent(west.urgentEvent(10))
        assertEquals(ZonedDateTime.of(2026, 12, 24, 8, 0, 0, 0, ny).toInstant(), west.scheduler.morningWakeAt)

        // Phone moves west to LA at same instant (now 3:00 AM PST): must reschedule to 8:00 AM PST (16:00Z), no alarm yet!
        west.zone = la
        west.coordinator.onTimezoneOrSettingsChanged()
        assertEquals(0, west.sink.alarmPosts().size)
        assertEquals(ZonedDateTime.of(2026, 12, 24, 8, 0, 0, 0, la).toInstant(), west.scheduler.morningWakeAt)

        // Even if the old 8:00 AM EST timer fires at 5:00 AM PST, guard prevents early ringing and keeps 8:00 AM PST.
        west.now = ZonedDateTime.of(2026, 12, 24, 5, 0, 0, 0, la).toInstant()
        west.coordinator.onMorningAlarmFired()
        assertEquals(0, west.sink.alarmPosts().size)
        assertEquals(ZonedDateTime.of(2026, 12, 24, 8, 0, 0, 0, la).toInstant(), west.scheduler.morningWakeAt)

        // Direction 2 (eastward: LA -> NY). At 6:00 AM PST, urgent arrives silently (scheduled 8:00 AM PST).
        val east = Harness(initialZone = la, initialLocal = LocalDateTime.of(2026, 12, 24, 6, 0))
        east.coordinator.onNotificationEvent(east.urgentEvent(11))
        assertEquals(0, east.sink.alarmPosts().size)
        // Phone moves east to NY at same instant (now 9:00 AM EST — daytime!): morning alarm fires immediately!
        east.zone = ny
        east.coordinator.onTimezoneOrSettingsChanged()
        assertEquals(1, east.sink.alarmPosts().size)
        assertNull(east.scheduler.morningWakeAt)

        // Direction 2b (eastward still inside night: LA 1:00 AM PST -> NY 4:00 AM EST): reschedules 3 hours earlier to 8:00 AM EST!
        val eastNight = Harness(initialZone = la, initialLocal = LocalDateTime.of(2026, 12, 24, 1, 0))
        eastNight.coordinator.onNotificationEvent(eastNight.urgentEvent(12))
        eastNight.zone = ny
        eastNight.coordinator.onTimezoneOrSettingsChanged()
        assertEquals(0, eastNight.sink.alarmPosts().size)
        assertEquals(ZonedDateTime.of(2026, 12, 24, 8, 0, 0, 0, ny).toInstant(), eastNight.scheduler.morningWakeAt)
    }

    @Test
    fun daylightSavingSpringForwardAndFallBackNights() {
        val la = ZoneId.of("America/Los_Angeles")

        // Spring forward: 2026-03-08 02:00 PST jumps to 03:00 PDT.
        // Urgent arrives at 2026-03-07 23:30 PST (07:30Z). Next 8:00 AM is 2026-03-08 08:00 PDT (15:00Z) = 7.5 hours later!
        val spring = Harness(initialZone = la, initialLocal = LocalDateTime.of(2026, 3, 7, 23, 30))
        spring.coordinator.onNotificationEvent(spring.urgentEvent(20))
        val wantSpring = ZonedDateTime.of(2026, 3, 8, 8, 0, 0, 0, la).toInstant()
        assertEquals(wantSpring, spring.scheduler.morningWakeAt)
        assertEquals(7 * 3600L + 30 * 60L, wantSpring.epochSecond - spring.now.epochSecond)

        // Fall back: 2026-11-01 02:00 PDT repeats as 01:00 PST.
        // Urgent arrives at 2026-10-31 23:30 PDT (06:30Z). Next 8:00 AM is 2026-11-01 08:00 PST (16:00Z) = 9.5 hours later!
        val fall = Harness(initialZone = la, initialLocal = LocalDateTime.of(2026, 10, 31, 23, 30))
        fall.coordinator.onNotificationEvent(fall.urgentEvent(21))
        val wantFall = ZonedDateTime.of(2026, 11, 1, 8, 0, 0, 0, la).toInstant()
        assertEquals(wantFall, fall.scheduler.morningWakeAt)
        assertEquals(9 * 3600L + 30 * 60L, wantFall.epochSecond - fall.now.epochSecond)
    }

    @Test
    fun morningAlarmWithOneUnreadSeveralUnreadAndNone() {
        val la = ZoneId.of("America/Los_Angeles")

        // Case 1: One unread at 8:00 AM -> sounds once for that notice with sent time.
        val one = Harness(initialZone = la, initialLocal = LocalDateTime.of(2026, 12, 24, 2, 15))
        one.coordinator.onNotificationEvent(one.urgentEvent(30, conv = "bot-a", title = "Scout: Heater fault"))
        one.setLocal(2026, 12, 24, 8, 0)
        one.coordinator.onMorningAlarmFired()
        assertEquals(1, one.sink.alarmPosts().size)
        assertEquals("alarm", one.sink.alarmPosts()[0].kind)
        assertTrue(one.sink.alarmPosts()[0].body.contains("02:15"))
        // Firing again produces no second sound.
        one.coordinator.onMorningAlarmFired()
        assertEquals(1, one.sink.alarmPosts().size)

        // Case 2: Several unread at 8:00 AM -> sounds ONCE for all of them together, listing sent times.
        val many = Harness(initialZone = la, initialLocal = LocalDateTime.of(2026, 12, 24, 1, 10))
        many.coordinator.onNotificationEvent(many.urgentEvent(31, conv = "bot-a", title = "Scout: Alert 1"))
        many.setLocal(2026, 12, 24, 4, 45)
        many.coordinator.onNotificationEvent(many.urgentEvent(32, conv = "bot-b", title = "Maple: Alert 2"))
        many.setLocal(2026, 12, 24, 8, 0)
        many.coordinator.onMorningAlarmFired()
        assertEquals(1, many.sink.alarmPosts().size)
        val summary = many.sink.alarmPosts()[0]
        assertEquals("summary_alarm", summary.kind)
        assertEquals(ConversationNotifier.MORNING_URGENT_NOTIFICATION_ID, summary.id)
        assertTrue(summary.body.contains("01:10"))
        assertTrue(summary.body.contains("04:45"))

        // Case 3a: Opened before 8:00 AM -> NO sound at 8:00 AM.
        val opened = Harness(initialZone = la, initialLocal = LocalDateTime.of(2026, 12, 24, 2, 0))
        opened.coordinator.onNotificationEvent(opened.urgentEvent(33, conv = "bot-a"))
        opened.coordinator.onNotificationOpened("bot-a", ConversationNotifier.notificationIdFor("bot-a", AlertLevel.URGENT), setOf(33))
        assertNull(opened.scheduler.morningWakeAt)
        opened.setLocal(2026, 12, 24, 8, 0)
        opened.coordinator.onMorningAlarmFired()
        assertEquals(0, opened.sink.alarmPosts().size)

        // Case 3b: Swiped away before 8:00 AM -> NO sound at 8:00 AM.
        val swiped = Harness(initialZone = la, initialLocal = LocalDateTime.of(2026, 12, 24, 2, 0))
        swiped.coordinator.onNotificationEvent(swiped.urgentEvent(34, conv = "bot-a"))
        swiped.coordinator.onNotificationSwiped("bot-a", ConversationNotifier.notificationIdFor("bot-a", AlertLevel.URGENT), setOf(34))
        assertNull(swiped.scheduler.morningWakeAt)
        swiped.setLocal(2026, 12, 24, 8, 0)
        swiped.coordinator.onMorningAlarmFired()
        assertEquals(0, swiped.sink.alarmPosts().size)

        // Case 3c: Read in chat on another device before 8:00 AM -> NO sound at 8:00 AM.
        // But a NEW urgent notice, which that read did not cover, still sounds at 8:00 AM!
        val elsewhere = Harness(initialZone = la, initialLocal = LocalDateTime.of(2026, 12, 24, 2, 0))
        elsewhere.coordinator.onNotificationEvent(elsewhere.urgentEvent(35, conv = "bot-a"))
        elsewhere.coordinator.onConversationReadElsewhere("bot-a", setOf(35))
        assertNull(elsewhere.scheduler.morningWakeAt)
        // Now a newer urgent arrives at 4:00 AM.
        elsewhere.setLocal(2026, 12, 24, 4, 0)
        elsewhere.coordinator.onNotificationEvent(elsewhere.urgentEvent(36, conv = "bot-a", title = "Scout: New issue"))
        assertNotNull(elsewhere.scheduler.morningWakeAt)
        elsewhere.setLocal(2026, 12, 24, 8, 0)
        elsewhere.coordinator.onMorningAlarmFired()
        assertEquals(1, elsewhere.sink.alarmPosts().size)
        assertEquals("Scout: New issue", elsewhere.sink.alarmPosts()[0].title)
    }

    @Test
    fun restartAndUpdateDuringNightRestoresSilentlyAndStillRingsAt8am() {
        val la = ZoneId.of("America/Los_Angeles")
        val h = Harness(initialZone = la, initialLocal = LocalDateTime.of(2026, 12, 24, 1, 30))

        // Overnight: one normal notice and one urgent notice arrive.
        h.coordinator.onNotificationEvent(h.normalEvent(40, conv = "bot-n", title = "Helper"))
        h.coordinator.onNotificationEvent(h.urgentEvent(41, conv = "bot-u", title = "Scout: Leak check"))
        assertEquals(0, h.sink.alarmPosts().size)

        // Simulate phone reboot or app update at 3:00 AM: fresh coordinator instance over same persisted kv store!
        h.sink.posts.clear()
        h.scheduler.morningWakeAt = null
        h.setLocal(2026, 12, 24, 3, 0)
        h.coordinator = h.newCoordinator()
        h.coordinator.onBootOrAppUpdate()

        // Both waiting notices are shown again SILENTLY, no alarm yet, and 8:00 AM wake is re-scheduled!
        assertEquals(0, h.sink.alarmPosts().size)
        assertEquals(2, h.sink.posts.size)
        assertTrue(h.sink.posts.all { it.silent })
        assertEquals(ZonedDateTime.of(2026, 12, 24, 8, 0, 0, 0, la).toInstant(), h.scheduler.morningWakeAt)

        // At 8:00 AM, the overnight urgent notice sounds once!
        h.sink.posts.clear()
        h.setLocal(2026, 12, 24, 8, 0)
        h.coordinator.onMorningAlarmFired()
        assertEquals(1, h.sink.alarmPosts().size)
        assertEquals("Scout: Leak check", h.sink.alarmPosts()[0].title)
    }

    @Test
    fun aBusyNightDoesNotPushOutTheUrgentNoticeThatWaitsForMorning() {
        val h = night()
        h.coordinator.onNotificationEvent(h.serverEvent(1, "scout"))
        for (id in 2L..80L) {
            h.coordinator.onNotificationEvent(h.serverEvent(id, "maple", urgency = "normal"))
        }
        assertEquals("the store stays bounded, without the oldest others", listOf(1L) + (32L..80L), h.store.allPending().map { it.eventId })
        h.setLocal(2026, 12, 24, 8, 0)
        h.coordinator.onMorningAlarmFired()
        assertEquals(listOf("scout: notice 1"), h.sink.alarmPosts().map { it.title })
    }

    @Test
    fun repeatOfSameAlertDoesNotRingAgain() {
        val h = Harness()
        val ev = h.urgentEvent(50, conv = "bot-1", title = "Scout: Disk full", body = "95% used")
        h.coordinator.onNotificationEvent(ev)
        assertEquals(1, h.sink.alarmPosts().size)

        // Exact same event ID delivered again -> does NOT ring again.
        h.coordinator.onNotificationEvent(ev)
        assertEquals(1, h.sink.alarmPosts().size)

        // Same alert content (even with a new ID while still active) -> does NOT ring again.
        h.coordinator.onNotificationEvent(ev.copy(id = 51))
        assertEquals(1, h.sink.alarmPosts().size)

        // Distinct urgent alert -> DOES ring once.
        h.coordinator.onNotificationEvent(ev.copy(id = 52, title = "Scout: Power lost", body = "UPS on battery"))
        assertEquals(2, h.sink.alarmPosts().size)
    }

    @Test
    fun aNewEmergencyWithTheSameWordsSoundsAgain() {
        val h = Harness()
        val first = h.emergencyEvent(70, title = "Caretaker: Guest cannot get in", body = "Front door")
        h.coordinator.onNotificationEvent(first)
        val id = h.sink.alarmPosts().single().id
        h.coordinator.onSilenceTimeout(id)
        h.coordinator.onConversationReadElsewhere("bot-1", setOf(70))

        // The same event again is a repeat, also after a restart.
        h.coordinator = h.newCoordinator()
        h.coordinator.onNotificationEvent(first)
        assertEquals(1, h.sink.alarmPosts().size)

        // The same words days later, or a minute later, are another guest at the door.
        h.now = h.now.plusSeconds(5 * 86_400)
        h.coordinator.onNotificationEvent(first.copy(id = 71, createdAtMs = h.now.toEpochMilli()))
        assertEquals(2, h.sink.alarmPosts().size)
        assertEquals("the second one stops by itself too", h.now.plusMillis(QuietWindow.ALARM_DURATION_MS), h.scheduler.silenceTimers[id])
        h.now = h.now.plusSeconds(60)
        h.coordinator.onNotificationEvent(first.copy(id = 72, createdAtMs = h.now.toEpochMilli()))
        assertEquals(3, h.sink.alarmPosts().size)
    }

    @Test
    fun readingOneChatOfABotLeavesItsNoticeInAnotherChat() {
        val h = night()
        val urgent = ConversationNotifier.notificationIdFor("bot-id-of-scout", AlertLevel.URGENT)
        h.coordinator.onNotificationEvent(h.serverEvent(1, "scout"))
        h.coordinator.onNotificationEvent(h.serverEvent(2, "scout"))
        h.sink.posts.clear()
        h.coordinator.onConversationReadElsewhere("bot-id-of-scout", setOf(2))

        // The shade showed the newer notice, which is read: it shows the unread one again, silently.
        assertFalse(urgent in h.sink.cancelled)
        assertEquals(listOf("Body 1"), h.sink.posts.map { it.body.substringAfter("— ") })
        assertEquals(listOf("silent_urgent"), h.sink.posts.map { it.kind })
        assertNotNull(h.scheduler.morningWakeAt)
        h.setLocal(2026, 12, 24, 8, 0)
        h.coordinator.onMorningAlarmFired()
        assertEquals(1, h.sink.alarmPosts().size)

        h.coordinator.onConversationReadElsewhere("bot-id-of-scout", setOf(1))
        assertTrue(urgent in h.sink.cancelled)
        assertTrue(h.store.allPending().isEmpty())
    }

    @Test
    fun aReadEventNamesTheNoticesThatWereRead() {
        assertEquals(
            ConversationReadEvent("bot-1", setOf(5L, 7L)),
            SseParser.parseConversationReadEvent("""{"conversationId":"bot-1","eventIds":[5,7]}"""),
        )
        assertNull(SseParser.parseConversationReadEvent("""{"conversationId":"bot-1"}"""))
        assertNull(SseParser.parseConversationReadEvent("""{"conversationId":"","eventIds":[5]}"""))
    }

    @Test
    fun lateDeliveryAfterOfflineCoalescesToOneSoundWithSentTimes() {
        val la = ZoneId.of("America/Los_Angeles")
        val h = Harness(initialZone = la, initialLocal = LocalDateTime.of(2026, 12, 24, 15, 0))

        val t1 = ZonedDateTime.of(2026, 12, 24, 14, 10, 0, 0, la).toInstant().toEpochMilli()
        val t2 = ZonedDateTime.of(2026, 12, 24, 14, 25, 0, 0, la).toInstant().toEpochMilli()

        // Two old urgent notices arrive back-to-back after offline.
        h.coordinator.onNotificationEvent(h.urgentEvent(60, conv = "bot-a", title = "Scout: First", createdAtMs = t1))
        h.coordinator.onNotificationEvent(h.urgentEvent(61, conv = "bot-b", title = "Maple: Second", createdAtMs = t2))
        assertEquals(0, h.sink.alarmPosts().size)
        assertNotNull(h.scheduler.lateBatchDelayMs)

        // When batch window flushes, ONE sound plays for both with each notice's sent time.
        h.coordinator.flushLateBatch()
        assertEquals(1, h.sink.alarmPosts().size)
        val batch = h.sink.alarmPosts()[0]
        assertEquals("summary_alarm", batch.kind)
        assertEquals(ConversationNotifier.LATE_URGENT_NOTIFICATION_ID, batch.id)
        assertTrue(batch.body.contains("14:10"))
        assertTrue(batch.body.contains("14:25"))
    }

    @Test
    fun unreadReplayAfterUpgradeFromV3ShowsSilentlyWithoutSound() {
        val la = ZoneId.of("America/Los_Angeles")
        val h = Harness(initialZone = la, initialLocal = LocalDateTime.of(2026, 12, 24, 14, 0))
        h.coordinator.onUnreadReplayEvent(h.urgentEvent(70, conv = "bot-a", title = "Scout: Waiting from v3"))
        assertEquals(0, h.sink.alarmPosts().size)
        assertEquals(1, h.sink.posts.size)
        assertTrue(h.sink.posts[0].silent)
    }

    @Test
    fun customQuietHoursAreRespectedAndTimeParsingValidates() {
        assertEquals(22 * 60 + 30, QuietWindow.parseHHMM("22:30"))
        assertEquals(7 * 60, QuietWindow.parseHHMM("07:00"))
        assertNull(QuietWindow.parseHHMM("25:00"))
        assertNull(QuietWindow.parseHHMM("bad"))

        val h = Harness(quietStart = 21 * 60, quietEnd = 6 * 60)
        h.setLocal(2026, 12, 23, 21, 30)
        h.coordinator.onNotificationEvent(h.urgentEvent(80))
        assertEquals(0, h.sink.alarmPosts().size)
        assertEquals(ZonedDateTime.of(2026, 12, 24, 6, 0, 0, 0, h.zone).toInstant(), h.scheduler.morningWakeAt)
    }

    /** An event as the server sends it: the conversation id has the bot's id, the URL its slug. */
    private fun Harness.serverEvent(id: Long, bot: String, urgency: String = "urgent", level: String = "", title: String = "$bot: notice $id", createdAtMs: Long = now.toEpochMilli()) =
        NotificationEvent(
            id = id, kind = "bot_alert", conversationId = "bot-id-of-$bot", conversationTitle = bot,
            title = title, body = "Body $id", url = "/bots/$bot?thread=t1", tag = "bot-id-of-$bot",
            urgency = urgency, alertLevel = level, createdAtMs = createdAtMs,
        )

    private fun night() = Harness(initialLocal = LocalDateTime.of(2026, 12, 24, 2, 0))

    @Test
    fun swipingAnotherNoticeOfTheSameBotKeepsTheWaitingUrgentOne() {
        val h = night()
        h.coordinator.onNotificationEvent(h.serverEvent(1, "scout"))
        h.coordinator.onNotificationEvent(h.serverEvent(2, "scout", urgency = "normal"))
        val normalId = ConversationNotifier.notificationIdFor("bot-id-of-scout", AlertLevel.NORMAL)
        h.coordinator.onNotificationSwiped("bot-id-of-scout", normalId, setOf(2))

        assertNotNull("the urgent notice is still unread, so 8 AM stays scheduled", h.scheduler.morningWakeAt)
        h.setLocal(2026, 12, 24, 8, 0)
        h.coordinator.onMorningAlarmFired()
        assertEquals(1, h.sink.alarmPosts().size)
        assertEquals(listOf(1L), h.store.allPending().map { it.eventId })
    }

    @Test
    fun openingTheChatInTheAppCountsAsOpeningItsNotices() {
        val h = night()
        h.coordinator.onNotificationEvent(h.serverEvent(1, "scout"))
        h.coordinator.onNotificationEvent(h.serverEvent(2, "maple"))
        // The app knows the chat on screen only by its URL, which has the bot's slug.
        h.coordinator.onConversationVisible(UrlNormalizer.conversationIdFromUrl("https://example.test/bots/scout")!!)

        assertEquals(listOf(2L), h.store.allPending().map { it.eventId })
        assertTrue(ConversationNotifier.notificationIdFor("bot-id-of-scout", AlertLevel.URGENT) in h.sink.cancelled)
        h.coordinator.onConversationVisible("bot-maple")
        assertNull(h.scheduler.morningWakeAt)
    }

    @Test
    fun anEmergencyKeepsSoundingWhenAnOpenChatMarksItRead() {
        val h = night()
        h.visibleConversations.add("bot-scout")
        h.coordinator.onNotificationEvent(h.serverEvent(1, "scout", level = "emergency"))
        val id = ConversationNotifier.notificationIdFor("bot-id-of-scout", AlertLevel.EMERGENCY)
        assertEquals(listOf(id), h.sink.alarmPosts().map { it.id })
        // A chat open on any screen reads the message at once; no one may be looking.
        h.coordinator.onConversationReadElsewhere("bot-id-of-scout", setOf(1))

        assertFalse("the alarm goes on", id in h.sink.cancelled)
        assertNotNull(h.scheduler.silenceTimers[id])
        assertEquals(listOf(1L), h.store.allPending().map { it.eventId })
        // Opening it on the phone stops it.
        h.coordinator.onNotificationOpened("bot-id-of-scout", id, setOf(1))
        assertTrue(id in h.sink.cancelled)
        assertTrue(h.store.allPending().isEmpty())
    }

    @Test
    fun openingOrSwipingOneOfSeveralStopsTheSoundForAll() {
        for (how in listOf("opened", "swiped", "chat")) {
            val h = night()
            h.coordinator.onNotificationEvent(h.serverEvent(1, "scout"))
            h.coordinator.onNotificationEvent(h.serverEvent(2, "maple"))
            h.setLocal(2026, 12, 24, 8, 0)
            h.coordinator.onMorningAlarmFired()
            val summary = ConversationNotifier.MORNING_URGENT_NOTIFICATION_ID
            assertNotNull(h.scheduler.silenceTimers[summary])

            val id = ConversationNotifier.notificationIdFor("bot-id-of-scout", AlertLevel.URGENT)
            when (how) {
                "opened" -> h.coordinator.onNotificationOpened("bot-id-of-scout", id, setOf(1))
                "swiped" -> h.coordinator.onNotificationSwiped("bot-id-of-scout", id, setOf(1))
                else -> h.coordinator.onConversationVisible("bot-scout")
            }
            assertTrue(how, summary in h.sink.silenced)
            assertNull(how, h.scheduler.silenceTimers[summary])
        }
    }

    @Test
    fun swipingTheSummaryKeepsTheNoticesItListsForTheNextUpdate() {
        val h = night()
        h.coordinator.onNotificationEvent(h.serverEvent(1, "scout"))
        h.coordinator.onNotificationEvent(h.serverEvent(2, "maple"))
        h.setLocal(2026, 12, 24, 8, 0)
        h.coordinator.onMorningAlarmFired()
        h.coordinator.onNotificationSwiped("", ConversationNotifier.MORNING_URGENT_NOTIFICATION_ID, emptySet())

        // Both are still in the shade, so an update shows both again, and neither sounds again.
        h.sink.posts.clear()
        h.coordinator = h.newCoordinator()
        h.coordinator.onBootOrAppUpdate()
        assertEquals(2, h.sink.posts.size)
        assertEquals(0, h.sink.alarmPosts().size)
    }

    @Test
    fun oneAlarmSoundsUntilTheLastSoundingNoticeIsDealtWith() {
        val log = mutableListOf<String>()
        val r = RingingNotices({ log.add("start") }, { log.add("stop") })
        r.remove(7) // nothing sounds
        r.add(1)
        r.add(1)
        r.add(2) // an urgent notice during an emergency
        r.remove(2)
        assertEquals(listOf("start"), log)
        r.remove(1)
        r.remove(1)
        assertEquals(listOf("start", "stop"), log)
        r.add(3)
        assertEquals(listOf("start", "stop", "start"), log)
    }

    @Test
    fun swipingASoundingNoticeEndsItsTimerAndVibration() {
        val h = Harness()
        h.coordinator.onNotificationEvent(h.serverEvent(1, "scout"))
        val id = h.sink.alarmPosts().single().id
        h.coordinator.onNotificationSwiped("bot-id-of-scout", id, setOf(1))
        assertEquals(listOf(id), h.sink.swipedAway)
        assertNull(h.scheduler.silenceTimers[id])
    }

    @Test
    fun aNoticeReadElsewhereWhileThePhoneWasOfflineDoesNotSound() {
        val h = Harness(initialLocal = LocalDateTime.of(2026, 12, 24, 15, 0))
        val sent = h.now.minusSeconds(1800).toEpochMilli()
        // On reconnecting, the server first says what was read, then sends what the phone missed.
        h.coordinator.onConversationReadElsewhere("bot-id-of-scout", setOf(1, 2, 4))
        h.coordinator.onNotificationEvent(h.serverEvent(1, "scout", createdAtMs = sent))
        h.coordinator.onNotificationEvent(h.serverEvent(2, "scout", urgency = "normal", createdAtMs = sent))
        h.coordinator.flushLateBatch()
        assertTrue(h.sink.posts.isEmpty())
        assertTrue(h.store.allPending().isEmpty())

        // One that was not read sounds, and an emergency always does.
        h.coordinator.onNotificationEvent(h.serverEvent(3, "scout", createdAtMs = sent))
        h.coordinator.flushLateBatch()
        h.coordinator.onNotificationEvent(h.serverEvent(4, "scout", level = "emergency", createdAtMs = sent))
        assertEquals(2, h.sink.alarmPosts().size)
    }
}
