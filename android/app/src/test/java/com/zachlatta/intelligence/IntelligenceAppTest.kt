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
        assertTrue(a != ConversationNotifier.notificationIdFor("workflow-abc"))
    }

    @Test
    fun conversationNotificationTitlePrefersConversationTitle() {
        val ev = NotificationEvent(
            id = 1, kind = "workflow_ask", conversationId = "workflow-abc",
            conversationTitle = "Billing fix", title = "Billing fix needs you", body = "Which plan?",
            url = "/workflow-runs/abc", tag = "",
        )
        assertEquals("Billing fix", ConversationNotifier.titleFor(ev))
        assertEquals("Billing fix needs you", ConversationNotifier.titleFor(ev.copy(conversationTitle = " ")))
    }

    @Test
    fun originOfDropsPathAndDefaultPorts() {
        assertEquals("https://intelligence.example.com", UrlNormalizer.originOf("https://intelligence.example.com/workflow-runs/1"))
        assertEquals("https://intelligence.example.com:8443", UrlNormalizer.originOf("https://intelligence.example.com:8443/"))
        assertEquals("http://localhost:8080", UrlNormalizer.originOf("http://localhost:8080"))
        assertNull(UrlNormalizer.originOf(""))
        assertNull(UrlNormalizer.originOf("ftp://x"))
    }
}
