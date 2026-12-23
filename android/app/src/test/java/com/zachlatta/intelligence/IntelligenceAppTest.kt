package com.zachlatta.intelligence

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class IntelligenceAppTest {

    @Test
    fun sseParserHandlesConnectedKeepaliveAndNotificationFrames() {
        val parser = SseParser()

        assertNull(parser.feedLine(": keepalive"))
        assertNull(parser.feedLine(""))

        assertNull(parser.feedLine("id: 42"))
        assertNull(parser.feedLine("event: notification"))
        assertNull(
            parser.feedLine(
                """data: {"id":42,"kind":"workflow_ask","conversationId":"workflow-abc","conversationTitle":"Billing fix","title":"Billing fix needs you","body":"Which plan?","url":"/workflow-runs/abc#item-t1.3"}""",
            ),
        )
        val frame = parser.feedLine("")
        assertNotNull(frame)
        assertEquals("notification", frame!!.event)
        assertEquals("42", frame.id)

        val ev = SseParser.parseNotificationEvent(frame.data)
        assertNotNull(ev)
        assertEquals(42L, ev!!.id)
        assertEquals("workflow_ask", ev.kind)
        assertEquals("workflow-abc", ev.conversationId)
        assertEquals("Billing fix", ev.conversationTitle)
        assertEquals("Which plan?", ev.body)
        assertEquals("/workflow-runs/abc#item-t1.3", ev.url)
    }

    @Test
    fun urlNormalizerValidatesAndResolves() {
        assertEquals("https://intelligence.example.com", UrlNormalizer.normalizeServerUrl("intelligence.example.com/"))
        assertEquals("https://intelligence.example.com:8443", UrlNormalizer.normalizeServerUrl("https://intelligence.example.com:8443/workflows"))
        assertEquals("http://localhost:8080", UrlNormalizer.normalizeServerUrl("http://localhost:8080/"))
        assertNull(UrlNormalizer.normalizeServerUrl("ftp://example.com"))
        assertNull(UrlNormalizer.normalizeServerUrl(""))

        assertEquals(
            "https://intelligence.example.com/workflow-runs/123#item-t1.2",
            UrlNormalizer.resolveTargetUrl("https://intelligence.example.com/", "/workflow-runs/123#item-t1.2"),
        )
        assertNull(UrlNormalizer.conversationIdFromUrl("https://intelligence.example.com/workflows#item-t1.2"))
        assertEquals(
            "workflow-456",
            UrlNormalizer.conversationIdFromUrl("https://intelligence.example.com/workflow-runs/456"),
        )
        assertNull(UrlNormalizer.conversationIdFromUrl("https://intelligence.example.com/account"))
    }

    @Test
    fun activeConversationTrackerTracksMultipleActivities() {
        ActiveConversationTracker.setVisible("main", "workflow-1")
        ActiveConversationTracker.setVisible("main-2", "workflow-2")

        assertTrue(ActiveConversationTracker.isConversationVisible("workflow-1"))
        assertTrue(ActiveConversationTracker.isConversationVisible("workflow-2"))
        assertFalse(ActiveConversationTracker.isConversationVisible("workflow-3"))

        ActiveConversationTracker.clearVisible("main")
        assertFalse(ActiveConversationTracker.isConversationVisible("workflow-1"))
        assertTrue(ActiveConversationTracker.isConversationVisible("workflow-2"))

        ActiveConversationTracker.clearVisible("main-2")
        assertFalse(ActiveConversationTracker.isConversationVisible("workflow-2"))
    }

    @Test
    fun validatedTargetUrlAllowsOnlySameOriginAndRootRelativePaths() {
        val server = "https://intelligence.example.com"

        // Valid same-origin URLs and root-relative paths
        assertEquals(
            "https://intelligence.example.com/workflow-runs/abc#item-t1.2",
            UrlNormalizer.validatedTargetUrl(server, "https://intelligence.example.com/workflow-runs/abc#item-t1.2"),
        )
        assertEquals(
            "https://intelligence.example.com/workflow-runs/abc#item-t1.2",
            UrlNormalizer.validatedTargetUrl(server, "/workflow-runs/abc#item-t1.2"),
        )
        assertEquals(
            "https://intelligence.example.com:443/workflow-runs/999",
            UrlNormalizer.validatedTargetUrl(server, "https://intelligence.example.com:443/workflow-runs/999"),
        )

        // Rejected: javascript:, file:, data:, protocol-relative, foreign origins, scheme/port mismatch
        assertNull(UrlNormalizer.validatedTargetUrl(server, "javascript:alert(1)"))
        assertNull(UrlNormalizer.validatedTargetUrl(server, "JAVASCRIPT:fetch('https://evil.example.com')"))
        assertNull(UrlNormalizer.validatedTargetUrl(server, "file:///etc/passwd"))
        assertNull(UrlNormalizer.validatedTargetUrl(server, "data:text/html,<script>alert(1)</script>"))
        assertNull(UrlNormalizer.validatedTargetUrl(server, "//evil.example.com/phish"))
        assertNull(UrlNormalizer.validatedTargetUrl(server, "https://evil.example.com/workflow-runs/abc"))
        assertNull(UrlNormalizer.validatedTargetUrl(server, "http://intelligence.example.com/workflow-runs/abc"))
        assertNull(UrlNormalizer.validatedTargetUrl(server, "https://intelligence.example.com:8443/workflow-runs/abc"))
        assertNull(UrlNormalizer.validatedTargetUrl("", "/workflow-runs/abc"))
    }

    @Test
    fun isSameOriginValidatesMicrophonePermissionOrigin() {
        val server = "https://intelligence.example.com"

        assertTrue(UrlNormalizer.isSameOrigin(server, "https://intelligence.example.com"))
        assertTrue(UrlNormalizer.isSameOrigin(server, "https://intelligence.example.com:443/workflow-runs/123"))
        assertFalse(UrlNormalizer.isSameOrigin(server, "http://intelligence.example.com"))
        assertFalse(UrlNormalizer.isSameOrigin(server, "https://intelligence.example.com:8443"))
        assertFalse(UrlNormalizer.isSameOrigin(server, "https://evil.example.com"))
        assertFalse(UrlNormalizer.isSameOrigin(server, "javascript:alert(1)"))
        assertFalse(UrlNormalizer.isSameOrigin(server, null))
        assertFalse(UrlNormalizer.isSameOrigin("", "https://intelligence.example.com"))
    }

    @Test
    fun conversationNotificationIdsAreStableAndClearOfTheServiceNotification() {
        val a = ConversationNotifier.notificationIdFor("workflow-abc")
        assertEquals(a, ConversationNotifier.notificationIdFor("workflow-abc"))
        assertTrue(a >= 2000)
        assertTrue(a != ConversationNotifier.SERVICE_NOTIFICATION_ID)
        assertTrue(a != ConversationNotifier.notificationIdFor("workflow-xyz"))
    }

    @Test
    fun conversationNotificationTitlePrefersEventTitle() {
        val ev = NotificationEvent(
            id = 1, kind = "workflow_ask", conversationId = "workflow-abc",
            conversationTitle = "Billing fix", title = "Billing fix needs you", body = "Which plan?",
            url = "/workflow-runs/abc", tag = "",
        )
        assertEquals("Billing fix needs you", ConversationNotifier.titleFor(ev))
        assertEquals("Billing fix", ConversationNotifier.titleFor(ev.copy(title = " ")))
    }

    @Test
    fun urgentAndEmergencyNoticesUseDedicatedChannelsAndNormalNeverCan() {
        val normal = NotificationEvent(
            id = 10, kind = "bot_reply", conversationId = "bot-1",
            conversationTitle = "Chief", title = "Chief", body = "Done",
            url = "/bots/chief", tag = "bot-1", urgency = "normal",
        )
        val urgent = normal.copy(id = 11, kind = "bot_alert", title = "Chief: Server down", urgency = "urgent")
        val emergency = urgent.copy(id = 12, title = "Chief: Guest locked out", alertLevel = "emergency")

        assertFalse(ConversationNotifier.isUrgent(normal))
        assertTrue(ConversationNotifier.isUrgent(urgent))
        assertTrue(ConversationNotifier.isUrgent(emergency))

        // Channel isolation: normal, low, empty, and unknown levels can NEVER use urgent/emergency channels.
        for (u in listOf("normal", "low", "", "high", "critical", "alarm")) {
            val ev = normal.copy(urgency = u, alertLevel = "")
            assertEquals("urgency=$u day", ConversationNotifier.CHANNEL_CONVERSATIONS, ConversationNotifier.channelFor(ev, quiet = false))
            assertEquals("urgency=$u night", ConversationNotifier.CHANNEL_CONVERSATIONS, ConversationNotifier.channelFor(ev, quiet = true))
        }
        assertEquals(ConversationNotifier.CHANNEL_URGENT_ALARM, ConversationNotifier.channelFor(urgent, quiet = false))
        assertEquals(ConversationNotifier.CHANNEL_URGENT_SILENT, ConversationNotifier.channelFor(urgent, quiet = true))
        assertEquals(ConversationNotifier.CHANNEL_EMERGENCY_ALARM, ConversationNotifier.channelFor(emergency, quiet = false))
        assertEquals(ConversationNotifier.CHANNEL_EMERGENCY_ALARM, ConversationNotifier.channelFor(emergency, quiet = true))

        val idNormal = ConversationNotifier.notificationIdFor("bot-1", AlertLevel.NORMAL)
        val idUrgent = ConversationNotifier.notificationIdFor("bot-1", AlertLevel.URGENT)
        val idEmergency = ConversationNotifier.notificationIdFor("bot-1", AlertLevel.EMERGENCY)
        assertTrue(idNormal != idUrgent && idUrgent != idEmergency && idNormal != idEmergency)

        val parsedEmergency = SseParser.parseNotificationEvent(
            """{"id":12,"kind":"bot_alert","conversationId":"bot-1","conversationTitle":"Chief","title":"Chief: Alert","body":"Need you","url":"/bots/chief","urgency":"urgent","alertLevel":"emergency","createdAt":"2026-12-24T03:00:00Z"}""",
        )
        assertNotNull(parsedEmergency)
        assertEquals("urgent", parsedEmergency!!.urgency)
        assertEquals("emergency", parsedEmergency.alertLevel)
        assertEquals(AlertLevel.EMERGENCY, QuietWindow.classify(parsedEmergency))
        assertTrue(parsedEmergency.createdAtMs > 0L)

        val parsedDefault = SseParser.parseNotificationEvent(
            """{"id":13,"kind":"bot_reply","conversationId":"bot-1","conversationTitle":"Chief","title":"Chief","body":"Hi","url":"/bots/chief"}""",
        )
        assertNotNull(parsedDefault)
        assertEquals("normal", parsedDefault!!.urgency)
        assertEquals("", parsedDefault.alertLevel)
        assertEquals(AlertLevel.NORMAL, QuietWindow.classify(parsedDefault))
    }

    @Test
    fun originOfDropsPathAndDefaultPorts() {
        assertEquals("https://intelligence.example.com", UrlNormalizer.originOf("https://intelligence.example.com/workflow-runs/1"))
        assertEquals("https://intelligence.example.com:8443", UrlNormalizer.originOf("https://intelligence.example.com:8443/"))
        assertEquals("http://localhost:8080", UrlNormalizer.originOf("http://localhost:8080"))
        assertNull(UrlNormalizer.originOf(""))
        assertNull(UrlNormalizer.originOf("ftp://x"))
    }

    @Test
    fun startUrlAppendsStartPathToNormalizedServer() {
        assertEquals("https://intelligence.example.com", UrlNormalizer.startUrl("https://intelligence.example.com/", ""))
        assertEquals("https://intelligence.example.com/bots", UrlNormalizer.startUrl("https://intelligence.example.com/", "/bots"))
        assertEquals("https://intelligence.example.com/bots", UrlNormalizer.startUrl("intelligence.example.com", "/bots"))
        assertEquals("https://intelligence.example.com:8443/bots", UrlNormalizer.startUrl("https://intelligence.example.com:8443/workflows", "/bots"))
        assertEquals("https://intelligence.example.com/bots", UrlNormalizer.startUrl("https://intelligence.example.com", "bots"))
    }

    @Test
    fun isBotsRootUrlMatchesOnlySameOriginBotsRoot() {
        val server = "https://intelligence.example.com"

        assertTrue(UrlNormalizer.isBotsRootUrl(server, "https://intelligence.example.com/bots"))
        assertTrue(UrlNormalizer.isBotsRootUrl(server, "https://intelligence.example.com/bots/"))
        assertTrue(UrlNormalizer.isBotsRootUrl(server, "https://intelligence.example.com/bots?tab=all"))
        assertFalse(UrlNormalizer.isBotsRootUrl(server, "https://intelligence.example.com/bots/chief"))
        assertFalse(UrlNormalizer.isBotsRootUrl(server, "https://intelligence.example.com/"))
        assertFalse(UrlNormalizer.isBotsRootUrl(server, "https://intelligence.example.com/login"))
        assertFalse(UrlNormalizer.isBotsRootUrl(server, "https://evil.example.com/bots"))
        assertFalse(UrlNormalizer.isBotsRootUrl(server, null))
    }

    @Test
    fun shouldRedirectHomeToBotsOnlyRedirectsSameOriginHomeInBotsMode() {
        val server = "https://intelligence.example.com"

        assertTrue(UrlNormalizer.shouldRedirectHomeToBots(server, "https://intelligence.example.com/", botsOnly = true))
        assertTrue(UrlNormalizer.shouldRedirectHomeToBots(server, "https://intelligence.example.com", botsOnly = true))
        assertFalse(UrlNormalizer.shouldRedirectHomeToBots(server, "https://intelligence.example.com/", botsOnly = false))
        assertFalse(UrlNormalizer.shouldRedirectHomeToBots(server, "https://intelligence.example.com/login", botsOnly = true))
        assertFalse(UrlNormalizer.shouldRedirectHomeToBots(server, "https://intelligence.example.com/bots", botsOnly = true))
        assertFalse(UrlNormalizer.shouldRedirectHomeToBots(server, "https://intelligence.example.com/bots/chief", botsOnly = true))
        assertFalse(UrlNormalizer.shouldRedirectHomeToBots(server, "https://intelligence.example.com/workflow-proposals/123", botsOnly = true))
        assertFalse(UrlNormalizer.shouldRedirectHomeToBots(server, "https://intelligence.example.com/workflow-runs/abc", botsOnly = true))
        assertFalse(UrlNormalizer.shouldRedirectHomeToBots(server, "https://intelligence.example.com/agent-tokens/xyz", botsOnly = true))
        assertFalse(UrlNormalizer.shouldRedirectHomeToBots(server, "https://evil.example.com/", botsOnly = true))
        assertFalse(UrlNormalizer.shouldRedirectHomeToBots(server, null, botsOnly = true))
    }

    @Test
    fun conversationIdFromUrlHandlesWorkflowRunsAndBots() {
        assertEquals(
            "workflow-456",
            UrlNormalizer.conversationIdFromUrl("https://intelligence.example.com/workflow-runs/456"),
        )
        assertEquals(
            "bot-chief",
            UrlNormalizer.conversationIdFromUrl("https://intelligence.example.com/bots/chief"),
        )
        assertEquals(
            "bot-chief",
            UrlNormalizer.conversationIdFromUrl("/bots/chief"),
        )
        assertEquals(
            "bot-00000000-0000-0000-0000-000000000001",
            UrlNormalizer.conversationIdFromUrl("https://intelligence.example.com/bots/00000000-0000-0000-0000-000000000001"),
        )
        assertNull(UrlNormalizer.conversationIdFromUrl("https://intelligence.example.com/bots"))
        assertNull(UrlNormalizer.conversationIdFromUrl("https://intelligence.example.com/bots/"))
        assertNull(UrlNormalizer.conversationIdFromUrl("https://intelligence.example.com/account"))
    }

    @Test
    fun notificationFilterAllowsBotsAndOwnerWorkflowEvents() {
        val workflowAsk = NotificationEvent(
            id = 1, kind = "workflow_ask", conversationId = "workflow-abc",
            conversationTitle = "Billing fix", title = "Billing fix needs you", body = "Which plan?",
            url = "/workflow-runs/abc", tag = "workflow-abc",
        )
        val workflowFailed = NotificationEvent(
            id = 6, kind = "workflow_failed", conversationId = "workflow-def",
            conversationTitle = "Deploy fix", title = "Workflow run failed: Deploy fix", body = "Build failed.",
            url = "/workflow-runs/def", tag = "run-failed-def",
        )
        val botAlert = NotificationEvent(
            id = 2, kind = "bot_alert", conversationId = "bot-00000000-0000-0000-0000-000000000001",
            conversationTitle = "Chief", title = "Chief: Morning brief", body = "All clear",
            url = "/bots/chief", tag = "bot-00000000-0000-0000-0000-000000000001",
        )
        val botReply = NotificationEvent(
            id = 3, kind = "bot_reply", conversationId = "bot-00000000-0000-0000-0000-000000000001",
            conversationTitle = "Chief", title = "Chief", body = "Done",
            url = "/bots/chief", tag = "bot-00000000-0000-0000-0000-000000000001",
        )
        val botsUrlOnly = NotificationEvent(
            id = 4, kind = "custom", conversationId = "bot-custom",
            conversationTitle = "Helper", title = "Helper", body = "Ping",
            url = "/bots/helper", tag = "bot-custom",
        )
        val unrelated = NotificationEvent(
            id = 5, kind = "gateway_budget", conversationId = "budget-1",
            conversationTitle = "Budget", title = "Budget alert", body = "Over cap",
            url = "/bots-archive/1", tag = "budget-1",
        )

        // Full app receives everything.
        assertTrue(NotificationFilter.shouldNotify(botsOnly = false, workflowAsk))
        assertTrue(NotificationFilter.shouldNotify(botsOnly = false, workflowFailed))
        assertTrue(NotificationFilter.shouldNotify(botsOnly = false, botAlert))
        assertTrue(NotificationFilter.shouldNotify(botsOnly = false, botReply))
        assertTrue(NotificationFilter.shouldNotify(botsOnly = false, botsUrlOnly))
        assertTrue(NotificationFilter.shouldNotify(botsOnly = false, unrelated))

        // Bots flavor receives bot notifications plus owner workflow asks and failures.
        assertTrue(NotificationFilter.shouldNotify(botsOnly = true, workflowAsk))
        assertTrue(NotificationFilter.shouldNotify(botsOnly = true, workflowFailed))
        assertTrue(NotificationFilter.shouldNotify(botsOnly = true, botAlert))
        assertTrue(NotificationFilter.shouldNotify(botsOnly = true, botReply))
        assertTrue(NotificationFilter.shouldNotify(botsOnly = true, botsUrlOnly))
        assertFalse(NotificationFilter.shouldNotify(botsOnly = true, unrelated))
    }

    @Test
    fun morningWakeStartsTheServiceFirstAndStillSoundsWhenAndroidRefusesIt() {
        val steps = mutableListOf<String>()
        UrgentAlarmReceiver.morningWake({ steps += "service" }, { steps += "sound" }, { steps += "refused" })
        assertEquals(listOf("service", "sound"), steps)

        steps.clear()
        UrgentAlarmReceiver.morningWake({ throw IllegalStateException("not allowed") }, { steps += "sound" }, { steps += "refused" })
        assertEquals(listOf("refused", "sound"), steps)
    }

    @Test
    fun intentActionsAreScopedToApplicationId() {
        assertTrue(MainActivity.ACTION_NOTIFICATION_BUTTON.startsWith("${BuildConfig.APPLICATION_ID}."))
        assertTrue(NotificationStreamService.ACTION_RECONNECT.startsWith("${BuildConfig.APPLICATION_ID}."))
        assertTrue(UrgentAlarmReceiver.ACTION_MORNING_WAKE.startsWith("${BuildConfig.APPLICATION_ID}."))
        assertTrue(UrgentAlarmReceiver.ACTION_SILENCE_TIMEOUT.startsWith("${BuildConfig.APPLICATION_ID}."))
        assertTrue(UrgentAlarmReceiver.ACTION_NOTIFICATION_DISMISSED.startsWith("${BuildConfig.APPLICATION_ID}."))
    }
}
