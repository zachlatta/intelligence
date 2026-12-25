package com.zachlatta.intelligence

import org.junit.Assert.assertEquals
import org.junit.Test

/** The service's own notification is posted again only when what it says changes for the owner. */
class ServiceNoticeTest {
    private val posts = mutableListOf<String>()
    private var uptimeMs = 1_000L
    private val notice = ServiceNotice("Connecting", "Connected", "Offline", { uptimeMs }, { posts.add(it) })

    /** A server restart as the stream sees it: it drops, a few tries fail, and one gets through. */
    private fun reconnects() {
        repeat(4) {
            notice.onReconnecting()
            uptimeMs += 10_000
        }
        notice.onConnected()
    }

    @Test
    fun routineReconnectsPostNothing() {
        notice.onReconnecting()
        assertEquals("what it already says", emptyList<String>(), posts)
        notice.onConnected()
        assertEquals(listOf("Connected"), posts)
        repeat(50) {
            uptimeMs += 600_000
            reconnects()
        }
        assertEquals(listOf("Connected"), posts)
    }

    @Test
    fun aLongOutageIsSaidOnceAndSoIsItsEnd() {
        notice.onConnected()
        posts.clear()
        notice.onReconnecting()
        uptimeMs += ServiceNotice.OFFLINE_AFTER_MS - 1
        notice.onReconnecting()
        assertEquals(emptyList<String>(), posts)
        uptimeMs += 1
        repeat(20) {
            notice.onReconnecting()
            uptimeMs += 30_000
        }
        assertEquals(listOf("Offline"), posts)
        notice.onConnected()
        notice.onConnected()
        assertEquals(listOf("Offline", "Connected"), posts)

        // The next outage has its own five minutes.
        uptimeMs += 60_000
        notice.onReconnecting()
        assertEquals(listOf("Offline", "Connected"), posts)
    }

    @Test
    fun whatTheOwnerMustDoIsSaidAtOnceAndOnce() {
        notice.onConnected()
        posts.clear()
        repeat(10) {
            notice.onOwnerNeeded("Sign in")
            uptimeMs += 30_000
            notice.onReconnecting() // each try begins with one
        }
        assertEquals(listOf("Sign in"), posts)
        notice.onConnected()
        assertEquals(listOf("Sign in", "Connected"), posts)
    }
}
