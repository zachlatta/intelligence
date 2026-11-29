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
                """data: {"id":42,"kind":"grimm_reply","conversationId":"grimm-abc","conversationTitle":"Billing fix","title":"Grimm · Billing fix","body":"Tests pass.","url":"/grimm/abc#item-t1.3"}""",
            ),
        )
        val frame = parser.feedLine("")
        assertNotNull(frame)
        assertEquals("notification", frame!!.event)
        assertEquals("42", frame.id)

        val ev = SseParser.parseNotificationEvent(frame.data)
        assertNotNull(ev)
        assertEquals(42L, ev!!.id)
        assertEquals("grimm_reply", ev.kind)
        assertEquals("grimm-abc", ev.conversationId)
        assertEquals("Billing fix", ev.conversationTitle)
        assertEquals("Tests pass.", ev.body)
        assertEquals("/grimm/abc#item-t1.3", ev.url)
    }

    @Test
    fun urlNormalizerValidatesAndResolves() {
        assertEquals("https://intelligence.example.com", UrlNormalizer.normalizeServerUrl("intelligence.example.com/"))
        assertEquals("https://intelligence.example.com:8443", UrlNormalizer.normalizeServerUrl("https://intelligence.example.com:8443/grimm"))
        assertEquals("http://localhost:8080", UrlNormalizer.normalizeServerUrl("http://localhost:8080/"))
        assertNull(UrlNormalizer.normalizeServerUrl("ftp://example.com"))
        assertNull(UrlNormalizer.normalizeServerUrl(""))

        assertEquals(
            "https://intelligence.example.com/grimm/123#item-t1.2",
            UrlNormalizer.resolveTargetUrl("https://intelligence.example.com/", "/grimm/123#item-t1.2"),
        )
        assertEquals(
            "grimm-123",
            UrlNormalizer.conversationIdFromUrl("https://intelligence.example.com/grimm/123#item-t1.2"),
        )
        assertEquals(
            "workflow-456",
            UrlNormalizer.conversationIdFromUrl("https://intelligence.example.com/workflow-runs/456"),
        )
        assertNull(UrlNormalizer.conversationIdFromUrl("https://intelligence.example.com/account"))
    }

    @Test
    fun activeConversationTrackerTracksMultipleActivities() {
        ActiveConversationTracker.setVisible("main", "grimm-1")
        ActiveConversationTracker.setVisible("bubble-a", "grimm-2")

        assertTrue(ActiveConversationTracker.isConversationVisible("grimm-1"))
        assertTrue(ActiveConversationTracker.isConversationVisible("grimm-2"))
        assertFalse(ActiveConversationTracker.isConversationVisible("grimm-3"))

        ActiveConversationTracker.clearVisible("main")
        assertFalse(ActiveConversationTracker.isConversationVisible("grimm-1"))
        assertTrue(ActiveConversationTracker.isConversationVisible("grimm-2"))

        ActiveConversationTracker.clearVisible("bubble-a")
        assertFalse(ActiveConversationTracker.isConversationVisible("grimm-2"))
    }
}
