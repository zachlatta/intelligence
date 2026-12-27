package com.zachlatta.intelligence

import com.zachlatta.intelligence.RestartPolicy.Request
import com.zachlatta.intelligence.RestartPolicy.Trouble.NO_CONNECTION
import com.zachlatta.intelligence.RestartPolicy.Trouble.RESTARTING
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class RestartPolicyTest {
    private val server = "https://intelligence.example.com"
    private val run = "$server/workflow-runs/00000000-0000-4000-8000-000000000001"

    private fun page(url: String, mainPage: Boolean = true, method: String = "GET") = Request(url, mainPage, method)

    private fun answered(request: Request, status: Int = 404, headers: Map<String, String>? = emptyMap()) =
        RestartPolicy.answered(server, request, status, headers)

    private fun unanswered(code: Int, description: String?, request: Request = page(run)) =
        RestartPolicy.unanswered(server, request, code, description)

    @Test
    fun aProxysAnswerIsARestart() {
        for (status in listOf(404, 500, 502, 503, 504, 599)) assertEquals("$status", RESTARTING, answered(page(run), status))
        assertEquals("no headers at all", RESTARTING, answered(page(run), headers = null))
        assertEquals(RESTARTING, answered(page(run), headers = mapOf("Server" to "example", "X-Intelligence-App" to "")))
    }

    @Test
    fun otherStatusesAreNot() {
        for (status in listOf(200, 303, 400, 401, 403, 405, 410, 429, 600)) assertNull("$status", answered(page(run), status))
    }

    @Test
    fun theServersOwnAnswerIsNotInWhateverCaseItsHeaderComes() {
        for (name in listOf("X-Intelligence-App", "x-intelligence-app", "X-INTELLIGENCE-APP")) {
            for (status in listOf(404, 500, 503)) assertNull("$name $status", answered(page(run), status, mapOf(name to "1")))
        }
    }

    @Test
    fun aPartOfAPageIsNot() {
        assertNull(answered(page(run, mainPage = false)))
        assertNull(unanswered(-6, "net::ERR_CONNECTION_REFUSED", page(run, mainPage = false)))
    }

    @Test
    fun anotherSiteAndTheSignInPageAreNot() {
        for (url in listOf(
            "https://example.org/workflow-runs/1", "http://intelligence.example.com/workflows", "$server:8443/workflows",
            "https://intelligence.example.com.example.org/", "about:blank", "data:text/html,x", "",
            "$server/login", "$server/login/", "$server/login?next=%2Fworkflows",
        )) {
            assertNull(url, answered(page(url)))
            assertNull(url, unanswered(-6, "net::ERR_CONNECTION_REFUSED", page(url)))
        }
        for (url in listOf(server, "$server/", "$server:443/workflows", "$server/logins", "$server/audit?q=a|b {c}#d")) {
            assertEquals(url, RESTARTING, answered(page(url)))
        }
        assertNull("no server set", RestartPolicy.answered("", page(run), 404, null))
    }

    @Test
    fun whatNothingAnsweredIsNoConnection() {
        for ((code, description) in listOf(
            -2 to "net::ERR_NAME_NOT_RESOLVED", -2 to null, -6 to "net::ERR_CONNECTION_REFUSED", -7 to "net::ERR_FAILED",
            -8 to "net::ERR_TIMED_OUT", -1 to "net::ERR_EMPTY_RESPONSE", -1 to "net::ERR_NETWORK_CHANGED",
            -1 to "net::ERR_CONNECTION_RESET", -1 to "net::ERR_INTERNET_DISCONNECTED",
        )) {
            assertEquals("$code $description", NO_CONNECTION, unanswered(code, description))
        }
    }

    @Test
    fun aStoppedLoadABadCertificateAndTheRestAreNot() {
        for ((code, description) in listOf(
            -1 to "net::ERR_ABORTED", -1 to "net::ERR_CACHE_MISS", -1 to "net::ERR_CERT_DATE_INVALID", -1 to null,
            -3 to "net::ERR_UNSUPPORTED_AUTH_SCHEME", -9 to "net::ERR_TOO_MANY_REDIRECTS", -10 to "net::ERR_UNKNOWN_URL_SCHEME",
            -11 to "net::ERR_SSL_PROTOCOL_ERROR", -12 to "net::ERR_INVALID_URL", -15 to null, -16 to null,
        )) {
            assertNull("$code $description", unanswered(code, description))
        }
    }

    @Test
    fun onlyAPageThatWasAskedForIsAskedForAgain() {
        assertTrue(RestartPolicy.repeats("GET"))
        for (method in listOf("POST", "PUT", "DELETE", "")) assertFalse(method, RestartPolicy.repeats(method))
    }

    @Test
    fun botsPagesAreKnown() {
        for (path in listOf("/bots", "/bots/", "/bots?new=1", "/bots/example", "/bots/example?thread=1", "/bots/channels/general")) {
            assertTrue(path, RestartPolicy.isBots(server, server + path))
        }
        for (url in listOf("$server/", "$server/bots-next", "$server/workflows?next=/bots", "https://example.org/bots", null)) {
            assertFalse("$url", RestartPolicy.isBots(server, url))
        }
    }

    @Test
    fun aTryThatNothingAnswersHasALimitThatGrowsAndTheLastHasNone() {
        assertEquals(listOf(15_000L, 30_000L, 60_000L, null), (0..3).map { RestartPolicy.tryLimitMs(it, 0) })
        assertEquals(15_000L, RestartPolicy.tryLimitMs(0, 105_000))
        assertNull("not past the 2 minutes", RestartPolicy.tryLimitMs(0, 105_001))
        assertNull(RestartPolicy.tryLimitMs(2, 60_001))
    }

    @Test
    fun aPageIsTheSameHoweverItIsWritten() {
        for ((a, b) in listOf(
            server to "$server/", "$run#reply" to run, "$server/bots/a%20b" to "$server/bots/a b",
            "https://Intelligence.example.com:443/bots?x=1" to "$server/bots?x=1", "$server/a%zz" to "$server/a%zz",
        )) {
            assertTrue("$a and $b", RestartPolicy.samePage(a, b))
        }
        for ((a, b) in listOf(run to "$server/workflows", "$server/bots/a?thread=1" to "$server/bots/a?thread=2", run to "")) {
            assertFalse("$a and $b", RestartPolicy.samePage(a, b))
        }
    }

    @Test
    fun aPageIsOnTheServerThatIsSet() {
        assertTrue(RestartPolicy.isOn(server, "$server/audit?q=a|b"))
        assertFalse(RestartPolicy.isOn("https://other.example.com", run))
        assertFalse(RestartPolicy.isOn("", run))
    }

    @Test
    fun itTriesAfter2And4And8AndThenEvery10SecondsFor2Minutes() {
        val waits = mutableListOf<Long>()
        var front = 0L
        while (true) {
            val wait = RestartPolicy.waitMs(waits.size, front) ?: break
            waits += wait
            front += wait
        }
        assertEquals(listOf(2_000L, 4_000L, 8_000L), waits.take(3))
        assertEquals(setOf(10_000L), waits.drop(3).toSet())
        assertEquals("the last one is within 2 minutes", 114_000L, front)
        assertNull(RestartPolicy.waitMs(0, 119_000))
    }
}
