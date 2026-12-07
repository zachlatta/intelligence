package com.zachlatta.intelligence

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * A run that failed before any agent started carries a Retry action in its notification event: the
 * app shows it as a button, and a tap POSTs to the run's retry route, then opens the new run.
 */
class NotificationActionsTest {

    private val server = "https://intelligence.example.com"

    @Test
    fun parsesARetryActionFromTheStream() {
        val ev = SseParser.parseNotificationEvent(
            """{"id":7,"kind":"workflow_failed","conversationId":"workflow-r1","title":"Nothing ran: Draft","body":"It stopped before any agent started. Tap Retry to start it again.","url":"/workflow-runs/r1",""" +
                """"actions":[{"action":"retry","title":"Retry","url":"/api/workflow-runs/r1/retry"}]}""",
        )
        assertNotNull(ev)
        assertEquals(listOf(NotificationAction("retry", "Retry", "/api/workflow-runs/r1/retry")), ev!!.actions)
    }

    @Test
    fun dropsActionsThatAreNotSameOriginApiRoutes() {
        val ev = SseParser.parseNotificationEvent(
            """{"conversationId":"workflow-r1","url":"/workflow-runs/r1","actions":[""" +
                """{"action":"retry","title":"Retry","url":"https://evil.example.com/api/x"},""" +
                """{"action":"retry","title":"Retry","url":"//evil.example.com/api/x"},""" +
                """{"action":"open","title":"Open","url":"/workflow-runs/r1"},""" +
                """{"action":"","title":"Retry","url":"/api/workflow-runs/r1/retry"},""" +
                """{"action":"retry","title":"","url":"/api/workflow-runs/r1/retry"}]}""",
        )
        assertNotNull(ev)
        assertTrue(ev!!.actions.isEmpty())
        // An event without actions (every older one) has none.
        val plain = SseParser.parseNotificationEvent("""{"conversationId":"workflow-a","url":"/workflow-runs/a"}""")
        assertTrue(plain!!.actions.isEmpty())
    }

    @Test
    fun postUrlIsTheServersOwnApiRoute() {
        assertEquals("https://intelligence.example.com/api/workflow-runs/r1/retry", NotificationActions.postUrl(server, "/api/workflow-runs/r1/retry"))
        assertNull(NotificationActions.postUrl(server, "/workflow-runs/r1"))
        assertNull(NotificationActions.postUrl(server, "//evil.example.com/api/x"))
        assertNull(NotificationActions.postUrl(server, "https://evil.example.com/api/x"))
        assertNull(NotificationActions.postUrl("", "/api/workflow-runs/r1/retry"))
        assertNull(NotificationActions.postUrl(server, null))
    }

    @Test
    fun opensTheNewRunOrTheNoticesPage() {
        val fallback = "/workflow-runs/r1"
        // Created: the retry's run, from Location.
        assertEquals("https://intelligence.example.com/workflow-runs/r2", NotificationActions.pageAfterPost(server, 201, "/workflow-runs/r2", fallback))
        // Refused (already retried, 409) or failed: the run the notice was about.
        assertEquals("https://intelligence.example.com/workflow-runs/r1", NotificationActions.pageAfterPost(server, 409, "/workflow-runs/r2", fallback))
        assertEquals("https://intelligence.example.com/workflow-runs/r1", NotificationActions.pageAfterPost(server, 0, null, fallback))
        // A Location elsewhere is never opened.
        assertEquals("https://intelligence.example.com/workflow-runs/r1", NotificationActions.pageAfterPost(server, 201, "https://evil.example.com/x", fallback))
        assertEquals(server, NotificationActions.pageAfterPost(server, 500, null, "javascript:alert(1)"))
    }
}
