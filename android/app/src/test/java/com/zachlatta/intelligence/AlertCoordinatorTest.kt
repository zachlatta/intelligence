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
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import kotlin.concurrent.thread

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

    private class FakeSink(private val uptimeMs: () -> Long) : NotificationSink {
        val sounding = mutableMapOf<Int, Long>()

        /** Runs while an alarm is posted, before it can be heard. */
        var whilePosting: () -> Unit = {}

        override fun soundingSince(notificationId: Int): Long? = sounding[notificationId]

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
            whilePosting()
            sounding[notificationId] = uptimeMs()
        }

        override fun showSounding(notificationId: Int, channelId: String, event: NotificationEvent) {
            posts.add(Posted("sounding", notificationId, channelId, event.title, event.body, true))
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
            sounding.remove(notificationId)
        }

        override fun cancel(notificationId: Int) {
            cancelled.add(notificationId)
            sounding.remove(notificationId)
        }

        override fun dismissed(notificationId: Int) {
            swipedAway.add(notificationId)
            sounding.remove(notificationId)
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
        val sink = FakeSink { now.toEpochMilli() }
        val scheduler = FakeScheduler()
        var zone: ZoneId = initialZone
        var now: Instant = ZonedDateTime.of(initialLocal, initialZone).toInstant()
        val visibleConversations = mutableSetOf<String>()

        /** The clock that no one can set: it runs with [now] in [passes], but not when a test sets the time. */
        var uptimeMs = 5_000_000L
        var bootCount = 7

        var coordinator = newCoordinator()

        fun newCoordinator(): AlertCoordinator = AlertCoordinator(
            store = PendingNoticeStore(kv),
            sink = sink,
            scheduler = scheduler,
            nowProvider = { now },
            zoneProvider = { zone },
            quietHoursProvider = { quietStart to quietEnd },
            quietFor = QuietFor(kv, { uptimeMs }, { bootCount }),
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

        fun passes(minutes: Long) {
            now = now.plusSeconds(minutes * 60)
            uptimeMs += minutes * 60_000
        }

        fun local(hour: Int, minute: Int, day: Int = 23): Instant =
            ZonedDateTime.of(2026, 12, day, hour, minute, 0, 0, zone).toInstant()

        /** A restart of the phone that takes [minutes]: the app starts anew and the uptime from zero. */
        fun phoneRestarts(minutes: Long) {
            now = now.plusSeconds(minutes * 60)
            uptimeMs = 30_000
            bootCount++
            appStartsAnew()
        }

        /** Android killed or updated the app: nothing but what it stored is left. */
        fun appStartsAnew() {
            sink.posts.clear()
            scheduler.morningWakeAt = null
            coordinator = newCoordinator()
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
    fun closingAnOlderCardLeavesANewerAlertRinging() {
        val h = Harness()
        h.coordinator.onNotificationEvent(h.urgentEvent(4))
        h.coordinator.onNotificationEvent(h.urgentEvent(5, body = "Another question"))
        h.coordinator.onCardClosed("bot-1", setOf(4L))
        assertEquals(listOf(5L), h.store.allPending().map { it.eventId })
        assertTrue(h.sink.cancelled.isEmpty())
        assertEquals(1, h.scheduler.silenceTimers.size)
    }

    @Test
    fun explicitClosureIncludesEmergencyAndIgnoresLateCopies() {
        val h = Harness()
        h.coordinator.onNotificationEvent(h.emergencyEvent(101))
        h.coordinator.onNotificationEvent(h.normalEvent(102))
        h.coordinator.onCardClosed("bot-1", setOf(101L, 103L))
        h.coordinator.onCardClosed("bot-1", setOf(101L))
        assertEquals(1, h.sink.alarmPosts().size)
        h.appStartsAnew()
        h.coordinator.onNotificationEvent(h.emergencyEvent(103))
        h.coordinator.onUnreadReplayEvent(h.emergencyEvent(101))
        assertEquals(listOf(102L), h.store.allPending().map { it.eventId })
        assertTrue(h.sink.alarmPosts().isEmpty())
        assertTrue(h.scheduler.silenceTimers.isEmpty())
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

    private fun Harness.runEvent(id: Long, body: String, kind: String = "workflow_ask", run: String = "r1") =
        normalEvent(id, conv = "workflow-$run", title = "Needs your reply: Draft", body = body)
            .copy(kind = kind, url = "/workflow-runs/$run")

    @Test
    fun aRestoreShowsOnlyTheNewestNoticeOfARun() {
        val h = Harness()
        h.coordinator.onNotificationEvent(h.runEvent(1, "Which colour?"))
        h.coordinator.onNotificationEvent(h.runEvent(2, "Which size?"))
        h.coordinator.onNotificationEvent(h.runEvent(3, "Another run's ask", run = "r2"))
        h.coordinator.onNotificationEvent(h.runEvent(4, "Ready to approve?"))
        assertEquals("each new ask is shown, and sounds", 4, h.sink.posts.count { !it.silent })

        h.appStartsAnew()
        h.coordinator.onBootOrAppUpdate()
        assertEquals(setOf("Another run's ask", "Ready to approve?"), h.sink.posts.map { it.body }.toSet())
        assertEquals(2, h.sink.posts.size)
        assertTrue(h.sink.posts.all { it.silent })

        // Its failure takes the ask's place.
        h.coordinator.onNotificationEvent(h.runEvent(5, "It stopped.", kind = "workflow_failed"))
        h.appStartsAnew()
        h.coordinator.onBootOrAppUpdate()
        assertEquals(setOf("Another run's ask", "It stopped."), h.sink.posts.map { it.body }.toSet())
    }

    @Test
    fun aStoreFromBeforeRestoresOnlyTheNewestAskOfARun() {
        val h = Harness()
        // What an older version stored: every ask of the run, the answered ones too.
        val asks = (1..4).joinToString(",") {
            """{"eventId":$it,"kind":"workflow_ask","conversationId":"workflow-r1","title":"Needs your reply","body":"Ask $it","url":"/workflow-runs/r1","urgency":"normal"}"""
        }
        h.kv.putString("pending_notices_v1", "[$asks]")
        h.coordinator.onBootOrAppUpdate()
        assertEquals(listOf("Ask 4"), h.sink.posts.map { it.body })
    }

    @Test
    fun anOrdinaryNoticeDeliveredAgainIsShownOnce() {
        val h = Harness()
        val ask = h.runEvent(1, "Which colour?")
        h.coordinator.onNotificationEvent(ask)
        h.coordinator.onNotificationEvent(ask)
        assertEquals(1, h.sink.posts.size)

        // Nor once a newer ask took its place, nor once it was opened.
        val next = h.runEvent(2, "Which size?")
        h.coordinator.onNotificationEvent(next)
        h.coordinator.onNotificationEvent(ask)
        assertEquals(2, h.sink.posts.size)
        h.coordinator.onNotificationOpened("workflow-r1", ConversationNotifier.notificationIdFor("workflow-r1"), setOf(2))
        h.coordinator.onNotificationEvent(next)
        assertEquals(2, h.sink.posts.size)

        // Two messages of a bot in the same words are two messages.
        h.coordinator.onNotificationEvent(h.normalEvent(3))
        h.coordinator.onNotificationEvent(h.normalEvent(4))
        assertEquals(4, h.sink.posts.size)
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

    // A sounding emergency stops only by a touch.

    private val emergencyId = ConversationNotifier.notificationIdFor("bot-id-of-scout", AlertLevel.EMERGENCY)

    /** Shows [bot]'s chat in the app and in a bubble, by its URL id and by its server id. */
    private fun Harness.shows(bot: String, openedAt: Long? = null) {
        for (id in listOf("bot-$bot", "bot-id-of-$bot")) {
            coordinator.onConversationVisible(id, openedAt)
            coordinator.onBubbleVisible(id, openedAt)
        }
    }

    private fun Harness.assertSounds(why: String) {
        assertFalse("$why: cancelled", emergencyId in sink.cancelled)
        assertFalse("$why: silenced", emergencyId in sink.silenced)
        assertNotNull("$why: its end stays set", scheduler.silenceTimers[emergencyId])
        assertTrue("$why: still unread", store.allPending().any { it.conversationId == "bot-id-of-scout" })
    }

    @Test
    fun anEmergencyKeepsSoundingWhenItsChatIsShownWithoutATouch() {
        for (ringsFirst in listOf(false, true)) {
            val h = night()
            if (!ringsFirst) h.shows("scout")
            h.sink.cancelled.clear()
            h.coordinator.onNotificationEvent(h.serverEvent(1, "scout", level = "emergency"))
            h.now = h.now.plusSeconds(5)
            h.shows("scout")
            h.shows("scout")
            h.assertSounds("page loaded")
            assertFalse(h.store.isDismissed(1))
        }
    }

    @Test
    fun anEmergencyStopsWhenAPersonBringsItsChatToTheFront() {
        for (bubble in listOf(false, true)) {
            val h = night()
            h.coordinator.onNotificationEvent(h.serverEvent(1, "scout", level = "emergency"))
            h.now = h.now.plusSeconds(5)
            if (bubble) h.coordinator.onBubbleVisible("bot-scout", h.now.toEpochMilli()) else h.coordinator.onConversationVisible("bot-scout", h.now.toEpochMilli())
            assertTrue(emergencyId in h.sink.cancelled)
            assertNull(h.scheduler.silenceTimers[emergencyId])
            assertTrue(h.store.allPending().isEmpty())
        }
    }

    @Test
    fun anEmergencyThatStartsAfterTheChatWasOpenedSoundsOnWhenThePageFinishes() {
        val h = night()
        val tapped = h.now.toEpochMilli()
        h.now = h.now.plusSeconds(2)
        h.coordinator.onNotificationEvent(h.serverEvent(1, "scout", level = "emergency"))
        h.now = h.now.plusSeconds(2)
        h.shows("scout", openedAt = tapped)
        h.assertSounds("opened before it began")
    }

    @Test
    fun anEmergencyKeepsSoundingWhenAnotherBotsChatOrNoticeIsOpened() {
        val h = night()
        h.coordinator.onNotificationEvent(h.serverEvent(1, "scout", level = "emergency"))
        h.coordinator.onNotificationEvent(h.serverEvent(2, "maple", level = "emergency"))
        h.now = h.now.plusSeconds(3)
        h.shows("maple", openedAt = h.now.toEpochMilli())
        val maple = ConversationNotifier.notificationIdFor("bot-id-of-maple", AlertLevel.EMERGENCY)
        assertTrue(maple in h.sink.cancelled)
        h.coordinator.onNotificationOpened("bot-id-of-maple", maple, setOf(2))
        h.coordinator.onNotificationSwiped("bot-id-of-maple", maple, setOf(2))
        h.assertSounds("another bot")
    }

    @Test
    fun aPageLoadStillClearsTheOtherNoticesOfTheBotWhileItsEmergencySounds() {
        val h = Harness()
        h.coordinator.onNotificationEvent(h.serverEvent(1, "scout"))
        h.coordinator.onNotificationEvent(h.serverEvent(2, "scout", urgency = "normal"))
        h.coordinator.onNotificationEvent(h.serverEvent(3, "scout", level = "emergency"))
        h.shows("scout")
        assertEquals(listOf(3L), h.store.allPending().map { it.eventId })
        assertTrue(ConversationNotifier.notificationIdFor("bot-id-of-scout", AlertLevel.URGENT) in h.sink.cancelled)
        h.assertSounds("urgent cleared")
    }

    @Test
    fun anEmergencyWhoseSoundHasEndedIsReadByAnOpenChatAsBefore() {
        val h = night()
        h.coordinator.onNotificationEvent(h.serverEvent(1, "scout", level = "emergency"))
        h.now = h.now.plusSeconds(25)
        h.coordinator.onSilenceTimeout(emergencyId)
        assertEquals(1, h.store.allPending().size)
        h.shows("scout")
        assertTrue(h.store.allPending().isEmpty())
    }

    @Test
    fun anEmergencySoundsOnThroughQuietForTheClockAndOtherNotices() {
        val h = Harness()
        h.coordinator.onNotificationEvent(h.serverEvent(1, "scout", level = "emergency"))
        h.coordinator.startQuietFor(1)
        h.assertSounds("quiet time started")
        h.coordinator.endQuietForEarly()
        h.assertSounds("quiet time ended")
        h.coordinator.onTimezoneOrSettingsChanged()
        h.assertSounds("clock or zone set")
        h.coordinator.onMorningAlarmFired()
        h.assertSounds("morning")
        h.coordinator.onNotificationEvent(h.serverEvent(2, "scout"))
        h.coordinator.onNotificationEvent(h.serverEvent(3, "scout", urgency = "normal"))
        h.coordinator.onUnreadReplayEvent(h.serverEvent(1, "scout", level = "emergency"))
        h.assertSounds("more notices")
        h.coordinator.onConversationReadElsewhere("bot-id-of-scout", setOf(1, 2, 3))
        h.assertSounds("read elsewhere")
    }

    /** The stream's thread posts the notice while a person opens the chat: what they did waits for its lock. */
    @Test
    fun whatAPersonDidBeforeAnEmergencyCouldBeHeardDoesNotStopIt() {
        val ways = mapOf<String, (Harness, Long) -> Unit>(
            "chat" to { h, at -> h.coordinator.onConversationVisible("bot-scout", at) },
            "bubble" to { h, at -> h.coordinator.onBubbleVisible("bot-scout", at) },
            "an older notice" to { h, at ->
                h.coordinator.onNotificationOpened("bot-id-of-scout", ConversationNotifier.notificationIdFor("bot-id-of-scout"), setOf(1), at)
            },
            "its own notice" to { h, at -> h.coordinator.onNotificationOpened("bot-id-of-scout", emergencyId, setOf(2), at) },
            "its own notice's swipe" to { h, at -> h.coordinator.onNotificationSwiped("bot-id-of-scout", emergencyId, setOf(2), at) },
            "an older emergency's notice" to { h, at -> h.coordinator.onNotificationOpened("bot-id-of-scout", emergencyId, setOf(1), at) },
            "an older emergency's swipe" to { h, at -> h.coordinator.onNotificationSwiped("bot-id-of-scout", emergencyId, setOf(1), at) },
        )
        for ((way, act) in ways) {
            val h = night()
            val posting = CountDownLatch(1)
            val published = CountDownLatch(1)
            h.sink.whilePosting = {
                posting.countDown()
                assertTrue(published.await(5, TimeUnit.SECONDS))
            }
            val stream = thread { h.coordinator.onNotificationEvent(h.serverEvent(2, "scout", level = "emergency")) }
            assertTrue(posting.await(5, TimeUnit.SECONDS))
            val touchedAt = h.now.toEpochMilli()
            val person = thread { act(h, touchedAt) }
            while (person.state != Thread.State.BLOCKED) Thread.sleep(1)
            h.now = h.now.plusMillis(400) // the post takes this long, and only then it sounds
            published.countDown()
            stream.join()
            person.join()
            h.assertSounds("$way, before it could be heard")
            assertEquals("$way: still sounds", h.now.toEpochMilli(), h.sink.sounding[emergencyId])
            assertFalse("$way: still unread", h.store.isDismissed(2))
            // Android took a tapped or swiped notice from the shade; what sounds is there to be stopped by.
            val taken = "emergency" in way || "own" in way
            assertEquals(way, if (taken) listOf("alarm", "sounding") else listOf("alarm"), h.sink.posts.map { it.kind })
            assertEquals(h.now.plusMillis(QuietWindow.ALARM_DURATION_MS - 400), h.scheduler.silenceTimers[emergencyId])

            h.now = h.now.plusMillis(1)
            act(h, h.now.toEpochMilli())
            assertNull("$way, after", h.sink.sounding[emergencyId])
            assertNull("$way, after: its timer", h.scheduler.silenceTimers[emergencyId])
            assertTrue("$way, after: read", h.store.isDismissed(2) && h.store.allPending().isEmpty())
        }
    }

    @Test
    fun anEmergencyThatTheFullStoreDroppedIsProtectedAndStopsAsAnyOther() {
        val stops = mapOf<String, (Harness, Long) -> Unit>(
            "chat" to { h, at -> h.coordinator.onConversationVisible("bot-scout", at) },
            "bubble" to { h, at -> h.coordinator.onBubbleVisible("bot-scout", at) },
            "notice" to { h, at -> h.coordinator.onNotificationOpened("bot-id-of-scout", emergencyId, setOf(51), at) },
            "swipe" to { h, at -> h.coordinator.onNotificationSwiped("bot-id-of-scout", emergencyId, setOf(51), at) },
        )
        for ((way, stop) in stops) {
            val h = night()
            for (i in 1L..50L) h.coordinator.onNotificationEvent(h.serverEvent(i, "other$i"))
            h.coordinator.onNotificationEvent(h.serverEvent(51, "scout", level = "emergency"))
            assertFalse("no room for it", h.store.containsEventId(51))
            h.now = h.now.plusSeconds(3)
            h.shows("scout")
            assertNotNull("$way: sounds on", h.sink.sounding[emergencyId])
            assertNotNull("$way: its end stays set", h.scheduler.silenceTimers[emergencyId])
            stop(h, h.now.toEpochMilli())
            assertNull("$way: stopped", h.sink.sounding[emergencyId])
            assertNull(h.scheduler.silenceTimers[emergencyId])
            assertTrue(h.store.isDismissed(51))
            assertEquals("the others wait", 50, h.store.awaitingMorningNotices().size)
        }
    }

    // An ordinary notice makes no sound at night, and does not wait for the morning.

    @Test
    fun anOrdinaryNoticeIsSilentAtNightAndNeverSoundsLater() {
        for ((hour, minute, silent) in listOf(
            Triple(22, 59, false),
            Triple(23, 0, true),
            Triple(2, 30, true),
            Triple(7, 59, true),
            Triple(8, 0, false),
        )) {
            val at = "%02d:%02d".format(hour, minute)
            val h = Harness(initialLocal = LocalDateTime.of(2026, 12, 24, hour, minute))
            h.coordinator.onNotificationEvent(h.normalEvent(1))
            val post = h.sink.posts.single()
            assertEquals(at, "normal", post.kind)
            assertEquals(at, ConversationNotifier.CHANNEL_CONVERSATIONS, post.channelId)
            assertEquals("$at: silent", silent, post.silent)
            assertFalse("$at: does not wait for the morning", h.store.allPending().single().awaitingMorningAlarm)
            assertNull("$at: no wake", h.scheduler.morningWakeAt)
            h.coordinator.onMorningAlarmFired()
            assertEquals("$at: no sound later", 0, h.sink.alarmPosts().size)
        }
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
    fun aNoticeSoundsSinceItCanBeHeard() {
        var now = 100L
        val r = RingingNotices({ now += 50 }, {}, { now }) // the tone takes a moment to start
        assertNull(r.since(1))
        r.add(1)
        assertEquals(150L, r.since(1))
        now = 1_000
        r.add(1) // the bot's next emergency
        assertEquals(1_000L, r.since(1))
        r.remove(1)
        assertNull(r.since(1))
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

    // Quiet for 1, 2 or 4 hours.

    @Test
    fun quietForStartsAndEveryNoticeButAnEmergencyIsSilent() {
        val h = Harness()
        assertNull(h.coordinator.quietUntil())
        h.coordinator.startQuietFor(2)
        assertEquals(h.local(16, 0), h.coordinator.quietUntil())

        h.passes(30)
        h.coordinator.onNotificationEvent(h.urgentEvent(1, conv = "bot-u"))
        h.coordinator.onNotificationEvent(h.normalEvent(2, conv = "bot-n"))
        assertEquals(listOf("silent_urgent", "normal"), h.sink.posts.map { it.kind })
        assertTrue(h.sink.posts.all { it.silent })
        assertEquals(h.local(16, 0), h.scheduler.morningWakeAt)

        h.coordinator.onNotificationEvent(h.emergencyEvent(3, conv = "bot-e"))
        assertEquals(listOf(ConversationNotifier.CHANNEL_EMERGENCY_ALARM), h.sink.alarmPosts().map { it.channelId })
        assertEquals(h.local(16, 0), h.coordinator.quietUntil())
    }

    @Test
    fun quietForEndsWithOneSoundForAllUrgentNoticesStillUnread() {
        val h = Harness()
        h.coordinator.startQuietFor(1)
        h.passes(10)
        h.coordinator.onNotificationEvent(h.urgentEvent(1, conv = "bot-a", title = "Status Bot: one"))
        h.passes(10)
        h.coordinator.onNotificationEvent(h.urgentEvent(2, conv = "bot-b", title = "Deploy Bot: two"))
        h.coordinator.onNotificationEvent(h.urgentEvent(3, conv = "bot-c", title = "Garden Bot: read"))
        h.coordinator.onNotificationSwiped("bot-c", ConversationNotifier.notificationIdFor("bot-c", AlertLevel.URGENT), setOf(3))

        // An alarm that comes a moment early waits for the end.
        h.passes(39)
        h.coordinator.onMorningAlarmFired()
        assertEquals(0, h.sink.alarmPosts().size)
        assertEquals(h.local(15, 0), h.scheduler.morningWakeAt)

        h.passes(1)
        assertNull(h.coordinator.quietUntil())
        h.coordinator.onMorningAlarmFired()
        val sound = h.sink.alarmPosts().single()
        assertEquals("summary_alarm", sound.kind)
        assertEquals("2 unread urgent notices from quiet time", sound.title)
        assertEquals("14:10 — Status Bot: one\n14:20 — Deploy Bot: two", sound.body)
        h.coordinator.onMorningAlarmFired()
        assertEquals("one sound", 1, h.sink.alarmPosts().size)

        // It is over: the next ones sound as they come.
        h.sink.posts.clear()
        h.coordinator.onNotificationEvent(h.urgentEvent(4, conv = "bot-d"))
        h.coordinator.onNotificationEvent(h.normalEvent(5, conv = "bot-n"))
        assertEquals(listOf(false, false), h.sink.posts.map { it.silent })
        assertEquals("alarm", h.sink.posts[0].kind)
    }

    @Test
    fun quietForWithNothingUnreadAtTheEndMakesNoSound() {
        val h = Harness()
        h.coordinator.startQuietFor(1)
        assertNull("nothing waits, so nothing is scheduled", h.scheduler.morningWakeAt)
        h.coordinator.onNotificationEvent(h.urgentEvent(1, conv = "bot-a"))
        h.coordinator.onConversationReadElsewhere("bot-a", setOf(1))
        assertNull(h.scheduler.morningWakeAt)
        h.passes(60)
        h.coordinator.onMorningAlarmFired()
        assertEquals(0, h.sink.alarmPosts().size)
    }

    @Test
    fun endingQuietForByATapMakesNoSoundThenOrLater() {
        val h = Harness()
        h.coordinator.startQuietFor(4)
        h.coordinator.onNotificationEvent(h.urgentEvent(1, conv = "bot-a"))
        h.coordinator.onNotificationEvent(h.normalEvent(2, conv = "bot-n"))
        h.passes(30)
        assertEquals(EndedQuiet(unreadUrgent = 1, soundsAt = null), h.coordinator.endQuietForEarly())
        assertNull(h.coordinator.quietUntil())
        assertNull(h.scheduler.morningWakeAt)
        assertTrue("both stay in the shade", h.sink.cancelled.isEmpty())
        assertEquals(2, h.store.allPending().size)
        h.passes(4 * 60)
        h.coordinator.onMorningAlarmFired()
        h.coordinator.onTimezoneOrSettingsChanged()
        h.appStartsAnew()
        h.coordinator.onBootOrAppUpdate()
        assertEquals(0, h.sink.alarmPosts().size)

        // It never sounded, so the bot saying the same again does.
        h.coordinator.onNotificationEvent(h.urgentEvent(3, conv = "bot-a"))
        assertEquals(1, h.sink.alarmPosts().size)
    }

    @Test
    fun endingQuietForByATapAtNightLeavesUrgentNoticesForMorning() {
        val h = Harness(initialLocal = LocalDateTime.of(2026, 12, 23, 22, 30))
        h.coordinator.startQuietFor(2)
        h.coordinator.onNotificationEvent(h.urgentEvent(1))
        h.passes(60)
        assertEquals(EndedQuiet(unreadUrgent = 1, soundsAt = h.local(8, 0, day = 24)), h.coordinator.endQuietForEarly())
        assertEquals(h.local(8, 0, day = 24), h.scheduler.morningWakeAt)
        h.passes(8 * 60 + 30)
        h.coordinator.onMorningAlarmFired()
        assertEquals(1, h.sink.alarmPosts().size)
    }

    @Test
    fun quietForThatEndsAtNightLeavesUrgentNoticesForMorning() {
        // Started just before 11 PM.
        val h = Harness(initialLocal = LocalDateTime.of(2026, 12, 23, 22, 59))
        h.coordinator.startQuietFor(1)
        h.coordinator.onNotificationEvent(h.urgentEvent(1, conv = "bot-a"))
        assertEquals(h.local(23, 59), h.coordinator.quietUntil())
        assertEquals(h.local(8, 0, day = 24), h.scheduler.morningWakeAt)

        h.passes(60)
        assertNull(h.coordinator.quietUntil())
        h.coordinator.onMorningAlarmFired()
        h.coordinator.onNotificationEvent(h.urgentEvent(2, conv = "bot-b"))
        assertEquals(0, h.sink.alarmPosts().size)
        assertEquals(h.local(8, 0, day = 24), h.scheduler.morningWakeAt)

        h.passes(8 * 60 + 1)
        h.coordinator.onMorningAlarmFired()
        val sound = h.sink.alarmPosts().single()
        assertEquals("2 unread urgent notices from overnight", sound.title)
    }

    @Test
    fun quietForThatOutlastsTheNightEndsAtItsOwnTime() {
        val h = Harness(initialLocal = LocalDateTime.of(2026, 12, 24, 7, 30))
        h.coordinator.onNotificationEvent(h.urgentEvent(1, conv = "bot-a"))
        assertEquals(h.local(8, 0, day = 24), h.scheduler.morningWakeAt)
        h.coordinator.startQuietFor(2)
        assertEquals("the one that waited for 8 AM waits longer", h.local(9, 30, day = 24), h.scheduler.morningWakeAt)
        h.passes(30)
        h.coordinator.onMorningAlarmFired()
        assertEquals(0, h.sink.alarmPosts().size)
        h.passes(90)
        h.coordinator.onMorningAlarmFired()
        assertEquals(1, h.sink.alarmPosts().size)
    }

    @Test
    fun quietForSurvivesARestartOfThePhone() {
        val h = Harness()
        h.coordinator.startQuietFor(2)
        h.coordinator.onNotificationEvent(h.urgentEvent(1, conv = "bot-a"))
        h.passes(20)
        h.phoneRestarts(minutes = 10)
        h.coordinator.onBootOrAppUpdate()
        assertEquals(h.local(16, 0), h.coordinator.quietUntil())
        assertEquals(h.local(16, 0), h.scheduler.morningWakeAt)
        assertTrue(h.sink.posts.single().silent)

        // The clock is set after the restart: still the two hours the owner chose.
        h.now = h.now.plusSeconds(3600)
        h.coordinator.onTimezoneOrSettingsChanged()
        assertEquals(h.local(17, 0), h.scheduler.morningWakeAt)
        h.passes(90)
        h.coordinator.onMorningAlarmFired()
        assertEquals(1, h.sink.alarmPosts().size)

        // A phone that was off when quiet time ended sounds once it is on.
        val off = Harness()
        off.coordinator.startQuietFor(1)
        off.coordinator.onNotificationEvent(off.urgentEvent(1))
        off.phoneRestarts(minutes = 90)
        off.coordinator.onBootOrAppUpdate()
        assertNull(off.coordinator.quietUntil())
        assertEquals(1, off.sink.alarmPosts().size)
    }

    @Test
    fun quietForSurvivesAnAppUpdateAndTheAppBeingKilled() {
        val h = Harness()
        h.coordinator.startQuietFor(2)
        h.coordinator.onNotificationEvent(h.urgentEvent(1, conv = "bot-a"))
        h.passes(20)
        h.appStartsAnew() // killed: the next notice finds the quiet time
        h.coordinator.onNotificationEvent(h.urgentEvent(2, conv = "bot-b"))
        assertTrue(h.sink.posts.single().silent)
        h.appStartsAnew() // updated
        h.coordinator.onBootOrAppUpdate()
        h.coordinator.onUnreadReplayEvent(h.urgentEvent(3, conv = "bot-c"))
        assertEquals(3, h.sink.posts.size)
        assertTrue(h.sink.posts.all { it.silent })
        assertEquals(h.local(16, 0), h.coordinator.quietUntil())
        assertEquals(h.local(16, 0), h.scheduler.morningWakeAt)
    }

    @Test
    fun quietForEndsAtTheRightMomentWhenTheZoneOrClockChanges() {
        // The zone: the same moment, shown in the new zone's time.
        val h = Harness()
        h.coordinator.startQuietFor(2)
        h.coordinator.onNotificationEvent(h.urgentEvent(1))
        val end = h.local(16, 0)
        h.zone = ZoneId.of("America/New_York") // 5 PM there, and 7 PM at the end
        h.coordinator.onTimezoneOrSettingsChanged()
        assertEquals(end, h.coordinator.quietUntil())
        assertEquals(end, h.scheduler.morningWakeAt)
        // A zone where it ends at night: morning there.
        h.zone = ZoneId.of("Europe/London") // midnight at the end
        h.coordinator.onTimezoneOrSettingsChanged()
        assertEquals(h.local(8, 0, day = 24), h.scheduler.morningWakeAt)

        // The clock: two hours are two hours, whichever way it is set.
        for (minutes in listOf(-180L, -5L, 5L, 180L)) {
            val c = Harness()
            c.coordinator.startQuietFor(2)
            c.coordinator.onNotificationEvent(c.urgentEvent(1))
            c.passes(30)
            c.now = c.now.plusSeconds(minutes * 60)
            c.coordinator.onMorningAlarmFired() // Android fires an alarm the clock jumped over
            assertEquals("$minutes", 0, c.sink.alarmPosts().size)
            c.coordinator.onTimezoneOrSettingsChanged()
            assertEquals("$minutes", c.now.plusSeconds(90 * 60), c.scheduler.morningWakeAt)
            c.passes(89)
            assertNotNull("$minutes", c.coordinator.quietUntil())
            c.passes(1)
            c.coordinator.onMorningAlarmFired()
            assertEquals("$minutes", 1, c.sink.alarmPosts().size)
        }
    }

    @Test
    fun anUrgentNoticeFromBeforeQuietForStopsSoundingAndDoesNotSoundAgainAtTheEnd() {
        val h = Harness()
        h.coordinator.onNotificationEvent(h.urgentEvent(1, conv = "bot-a"))
        h.coordinator.onNotificationEvent(h.emergencyEvent(2, conv = "bot-e"))
        val urgent = ConversationNotifier.notificationIdFor("bot-a", AlertLevel.URGENT)
        val emergency = ConversationNotifier.notificationIdFor("bot-e", AlertLevel.EMERGENCY)
        h.coordinator.startQuietFor(1)
        assertTrue(urgent in h.sink.silenced)
        assertFalse("an emergency goes on", emergency in h.sink.silenced)
        assertEquals(setOf(emergency), h.scheduler.silenceTimers.keys)

        h.sink.posts.clear()
        h.passes(10)
        h.coordinator.onNotificationEvent(h.urgentEvent(3, conv = "bot-b", title = "Status Bot: during"))
        h.passes(50)
        h.coordinator.onMorningAlarmFired()
        assertEquals(listOf("Status Bot: during"), h.sink.alarmPosts().map { it.title })
    }

    @Test
    fun choosingAgainReplacesTheQuietTimeThatRuns() {
        val h = Harness()
        h.coordinator.startQuietFor(4)
        h.coordinator.onNotificationEvent(h.urgentEvent(1))
        h.passes(30)
        h.coordinator.startQuietFor(1)
        assertEquals(h.local(15, 30), h.coordinator.quietUntil())
        assertEquals(h.local(15, 30), h.scheduler.morningWakeAt)
    }

    // An update of the app in quiet time: the server replays what is unread, also what is days old.

    private fun Harness.replay(id: Long, sentAt: Instant?, conv: String = "bot-$id") =
        coordinator.onUnreadReplayEvent(urgentEvent(id, conv = conv, title = "Notice $id", createdAtMs = sentAt?.toEpochMilli() ?: 0L))

    /** Every replayed notice is in the shade without a sound, and only [waiting] sound, once, at [wakeAt]. */
    private fun Harness.assertWaiting(why: String, wakeAt: Instant?, vararg waiting: Long) {
        assertEquals("$why: no sound now", 0, sink.alarmPosts().size)
        assertTrue("$why: shown", sink.posts.isNotEmpty() && sink.posts.all { it.kind == "silent_urgent" })
        assertEquals("$why: waiting", waiting.toList(), store.awaitingMorningNotices().map { it.eventId })
        assertEquals("$why: wake", wakeAt, scheduler.morningWakeAt)
    }

    private fun updatedAt645() = Harness(initialLocal = LocalDateTime.of(2026, 12, 24, 6, 45))

    @Test
    fun anOldUrgentNoticeReplayedAtNightNeverSounds() {
        val h = updatedAt645()
        h.replay(1, h.local(15, 0, day = 19))
        h.assertWaiting("five days old", null)
        assertEquals("nor is a wake touched", 0, h.scheduler.morningCancelCount)

        // It stays unread, and neither a second replay, a restart nor the morning makes it sound.
        h.replay(1, h.local(15, 0, day = 19))
        assertEquals(1, h.sink.posts.size)
        h.appStartsAnew()
        h.coordinator.onBootOrAppUpdate()
        h.assertWaiting("restored", null)
        h.setLocal(2026, 12, 24, 8, 0)
        h.coordinator.onMorningAlarmFired()
        h.coordinator.onTimezoneOrSettingsChanged()
        assertEquals(0, h.sink.alarmPosts().size)
        assertEquals(listOf(1L), h.store.allPending().map { it.eventId })
    }

    @Test
    fun anUrgentNoticeOfThisNightThatIsReplayedSoundsOnceInTheMorning() {
        val h = updatedAt645()
        h.replay(1, h.local(23, 22))
        h.assertWaiting("sent this night", h.local(8, 0, day = 24), 1)
        h.setLocal(2026, 12, 24, 8, 0)
        h.coordinator.onMorningAlarmFired()
        h.coordinator.onMorningAlarmFired()
        assertEquals(listOf("Sent 23:22 — Need you"), h.sink.alarmPosts().map { it.body })
    }

    @Test
    fun ofOldAndNewReplayedNoticesOnlyTheNewOneSounds() {
        // Of two bots, and of one: an old notice leaves the wake of the newer one as it is.
        for (sameBot in listOf(false, true)) {
            for (order in listOf(listOf(1L, 2L), listOf(2L, 1L))) {
                val h = updatedAt645()
                val sent = mapOf(1L to h.local(15, 0, day = 19), 2L to h.local(23, 22))
                for (id in order) h.replay(id, sent[id], conv = if (sameBot) "bot-a" else "bot-$id")
                h.assertWaiting("$order, same bot $sameBot", h.local(8, 0, day = 24), 2)
                assertEquals(0, h.scheduler.morningCancelCount)
                h.setLocal(2026, 12, 24, 8, 0)
                h.coordinator.onMorningAlarmFired()
                assertEquals("$order", listOf("Notice 2"), h.sink.alarmPosts().map { it.title })
            }
        }
    }

    @Test
    fun aReplayedNoticeWaitsFromTheVeryStartOfTheNight() {
        val start = Harness().local(23, 0)
        for ((ms, waits) in listOf(-60_000L to false, -1L to false, 0L to true, 1L to true, 60_000L to true)) {
            // Replayed before midnight and after it.
            for ((day, hour) in listOf(23 to 23, 24 to 0, 24 to 6)) {
                val h = Harness(initialLocal = LocalDateTime.of(2026, 12, day, hour, 45))
                h.replay(1, start.plusMillis(ms))
                if (waits) h.assertWaiting("$ms at $hour", h.local(8, 0, day = 24), 1) else h.assertWaiting("$ms at $hour", null)
            }
        }
        // The start of the last night is no start of this one, nor is a window without midnight in it.
        val h = updatedAt645()
        h.replay(1, h.local(23, 30, day = 22))
        h.assertWaiting("last night", null)
        val early = Harness(initialLocal = LocalDateTime.of(2026, 12, 24, 6, 45), quietStart = 60, quietEnd = 7 * 60)
        early.replay(1, early.local(0, 59, day = 24))
        early.assertWaiting("before 1 AM", null)
        early.replay(2, early.local(1, 0, day = 24))
        early.assertWaiting("from 1 AM", early.local(7, 0, day = 24), 2)
    }

    @Test
    fun aReplayedNoticeWithoutAUsableSendTimeStillSounds() {
        for (ms in listOf(0L, -1L)) {
            val h = updatedAt645()
            h.replay(1, Instant.ofEpochMilli(ms))
            h.assertWaiting("sent at $ms", h.local(8, 0, day = 24), 1)
            h.setLocal(2026, 12, 24, 8, 0)
            h.coordinator.onMorningAlarmFired()
            assertEquals(1, h.sink.alarmPosts().size)
        }
        // The server's clock is ahead of the phone's.
        val h = updatedAt645()
        h.replay(1, h.now.plusSeconds(300))
        h.assertWaiting("from the future", h.local(8, 0, day = 24), 1)
    }

    @Test
    fun byDayNoReplayedNoticeSoundsOrWaits() {
        val h = Harness()
        h.replay(1, h.local(15, 0, day = 19))
        h.replay(2, h.local(3, 0))
        h.replay(3, h.now)
        h.replay(4, null)
        h.assertWaiting("by day", null)
    }

    @Test
    fun aReplayInQuietForWaitsOnlyForNoticesSentSinceItBegan() {
        val h = Harness()
        val began = h.now
        h.coordinator.startQuietFor(2)
        h.passes(30)
        h.appStartsAnew() // updated
        h.coordinator.onBootOrAppUpdate()
        h.replay(1, h.local(15, 0, day = 19))
        h.replay(2, began.minusMillis(1))
        h.replay(3, h.local(3, 0)) // the night before is over
        h.assertWaiting("before it began", null)
        h.replay(4, began)
        h.replay(5, began.plusSeconds(600))
        h.replay(6, null)
        assertEquals(setOf(4L, 5L, 6L), h.store.awaitingMorningNotices().map { it.eventId }.toSet())
        assertEquals(h.local(16, 0), h.scheduler.morningWakeAt)
        h.passes(90)
        h.coordinator.onMorningAlarmFired()
        assertEquals("3 unread urgent notices from quiet time", h.sink.alarmPosts().single().title)
    }

    @Test
    fun theStartOfQuietForSurvivesARestartASetClockAndAnotherZone() {
        val changes = mapOf<String, Harness.() -> Unit>(
            "restart" to { phoneRestarts(minutes = 10) },
            "clock forward" to { now = now.plusSeconds(3 * 3600) },
            "clock back" to { now = now.minusSeconds(3 * 3600) },
            "zone" to { zone = ZoneId.of("America/New_York") },
        )
        for ((why, change) in changes) {
            val h = Harness()
            h.coordinator.startQuietFor(4)
            h.passes(30)
            val before = h.now
            h.change()
            // The start by the clock as it is now.
            val began = if ("clock" in why) h.now.minusSeconds(30 * 60) else before.minusSeconds(30 * 60)
            h.coordinator.onTimezoneOrSettingsChanged()
            val end = h.coordinator.quietUntil()
            h.replay(1, began.minusSeconds(60))
            h.assertWaiting(why, null)
            h.replay(2, began.plusSeconds(60))
            h.assertWaiting(why, end, 2)
        }
    }

    @Test
    fun choosingQuietForAgainGoesOnWithTheQuietTimeThatRuns() {
        val h = Harness()
        h.coordinator.startQuietFor(4)
        h.passes(3 * 60 + 30)
        h.coordinator.startQuietFor(4)
        h.passes(60)
        h.replay(1, h.local(13, 59))
        h.assertWaiting("before the first", null)
        h.replay(2, h.local(14, 10))
        h.assertWaiting("in the first", h.local(21, 30), 2)

        // Ended by hand by day, it is over: the next one begins anew.
        val again = Harness()
        again.coordinator.startQuietFor(2)
        again.passes(30)
        again.coordinator.endQuietForEarly()
        again.passes(10)
        again.coordinator.startQuietFor(1)
        again.passes(10)
        again.replay(1, again.local(14, 10))
        again.assertWaiting("in the one that ended", null)
    }

    @Test
    fun quietForAndTheNightThatMeetAreOneQuietTime() {
        // Quiet from 10:30 PM and into the night: while it runs, after it ended, and ended by hand.
        for (hours in listOf(4, 1)) {
            for (byHand in listOf(false, true)) {
                val h = Harness(initialLocal = LocalDateTime.of(2026, 12, 23, 22, 30))
                h.coordinator.startQuietFor(hours)
                h.passes(45)
                if (byHand) h.coordinator.endQuietForEarly()
                h.passes(60)
                h.appStartsAnew()
                h.coordinator.onBootOrAppUpdate()
                val why = "$hours hours, by hand $byHand"
                h.replay(1, h.local(22, 29))
                h.assertWaiting(why, null)
                h.replay(2, h.local(22, 40))
                h.assertWaiting(why, h.local(8, 0, day = 24), 2)
            }
        }

        // It ends just as the night begins.
        val meets = Harness(initialLocal = LocalDateTime.of(2026, 12, 23, 22, 0))
        meets.coordinator.startQuietFor(1)
        meets.passes(8 * 60)
        meets.replay(1, meets.local(22, 10))
        meets.assertWaiting("meets", meets.local(8, 0, day = 24), 1)

        // It ended before the night, so what came in it is not of this quiet time.
        val apart = Harness(initialLocal = LocalDateTime.of(2026, 12, 23, 21, 0))
        apart.coordinator.startQuietFor(1)
        apart.passes(9 * 60)
        apart.replay(1, apart.local(21, 10))
        apart.assertWaiting("apart", null)

        // Started in the night, it goes on after it: the night's notices wait for its end.
        val after = Harness(initialLocal = LocalDateTime.of(2026, 12, 23, 22, 30))
        after.coordinator.startQuietFor(1)
        after.passes(9 * 60)
        after.coordinator.startQuietFor(2)
        after.passes(45)
        after.replay(1, after.local(22, 29))
        after.assertWaiting("before all", null)
        after.replay(2, after.local(22, 40))
        after.replay(3, after.local(23, 22))
        after.assertWaiting("night, then quiet for", after.local(9, 30, day = 24), 2, 3)
    }

    @Test
    fun quietForStoredByAnOlderAppBeganAtMostItsLongestChoiceBeforeItsEnd() {
        for (extra in listOf("", " 0", " -5", " x")) {
            val h = Harness()
            val end = h.now.plusSeconds(3600)
            h.kv.data["quiet_for_v1"] = "${end.toEpochMilli()} ${h.uptimeMs + 3_600_000} ${h.bootCount}$extra"
            h.coordinator.onBootOrAppUpdate()
            assertEquals("'$extra'", end, h.coordinator.quietUntil())
            h.replay(1, h.local(15, 0, day = 19))
            h.assertWaiting("'$extra' old", null)
            h.replay(2, h.now.minusSeconds(60))
            h.assertWaiting("'$extra' may be of it", end, 2)
        }
    }

    @Test
    fun theNightBeginsAtTheRightMomentWhenTheClocksChange() {
        fun check(why: String, zone: String, update: LocalDateTime, start: Int, end: Int, began: String) {
            val z = ZoneId.of(zone)
            val from = Instant.parse(began)
            for ((ms, waits) in listOf(-1L to false, 0L to true)) {
                val h = Harness(initialZone = z, initialLocal = update, quietStart = start, quietEnd = end)
                h.replay(1, from.plusMillis(ms))
                assertEquals("$why $ms", waits, h.scheduler.morningWakeAt != null)
            }
        }
        val la = "America/Los_Angeles"
        val night = QuietWindow.DEFAULT_START_MINUTES
        val morning = QuietWindow.DEFAULT_END_MINUTES
        check("spring", la, LocalDateTime.of(2026, 3, 8, 6, 45), night, morning, "2026-03-08T07:00:00Z")
        check("fall", la, LocalDateTime.of(2026, 11, 1, 6, 45), night, morning, "2026-11-01T06:00:00Z")
        // 2:30 AM does not exist: the clock goes from 2 to 3 AM, when it is quiet at once.
        check("in the gap", la, LocalDateTime.of(2026, 3, 8, 3, 10), 150, morning, "2026-03-08T10:00:00Z")
        // 1:30 AM comes twice: the first one counts, so nothing is missed.
        check("twice", la, LocalDateTime.of(2026, 11, 1, 6, 45), 90, morning, "2026-11-01T08:30:00Z")
        // The clock goes from midnight to 1 AM.
        check("gap at midnight", "Africa/Cairo", LocalDateTime.of(2026, 4, 24, 6, 45), 30, morning, "2026-04-23T22:00:00Z")
    }
}
