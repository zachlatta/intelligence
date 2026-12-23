package com.zachlatta.intelligence

import android.os.Build
import android.view.HapticFeedbackConstants
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class HapticsTest {

    @Test
    fun wireNamesAcceptOnlyFixedList() {
        assertEquals(HapticCue.TICK, HapticCue.fromWireName("tick"))
        assertEquals(HapticCue.CONFIRM, HapticCue.fromWireName("confirm"))
        assertEquals(HapticCue.REJECT, HapticCue.fromWireName("reject"))
        assertEquals(HapticCue.LONG_PRESS, HapticCue.fromWireName("long_press"))

        assertNull(HapticCue.fromWireName(null))
        assertNull(HapticCue.fromWireName(""))
        assertNull(HapticCue.fromWireName("TICK"))
        assertNull(HapticCue.fromWireName(" tick "))
        assertNull(HapticCue.fromWireName("vibrate"))
        assertNull(HapticCue.fromWireName("""{"cue":"tick"}"""))
    }

    @Test
    fun constantsMapBySdkLevel() {
        // Android 14+ (API 34+): uses SEGMENT_TICK for tick, CONFIRM/REJECT, LONG_PRESS.
        assertEquals(HapticFeedbackConstants.SEGMENT_TICK, HapticConstants.forCue(HapticCue.TICK, Build.VERSION_CODES.UPSIDE_DOWN_CAKE))
        assertEquals(HapticFeedbackConstants.CONFIRM, HapticConstants.forCue(HapticCue.CONFIRM, Build.VERSION_CODES.UPSIDE_DOWN_CAKE))
        assertEquals(HapticFeedbackConstants.REJECT, HapticConstants.forCue(HapticCue.REJECT, Build.VERSION_CODES.UPSIDE_DOWN_CAKE))
        assertEquals(HapticFeedbackConstants.LONG_PRESS, HapticConstants.forCue(HapticCue.LONG_PRESS, Build.VERSION_CODES.UPSIDE_DOWN_CAKE))

        // Android 11..13 (API 30..33): falls back to CLOCK_TICK for tick, keeps CONFIRM/REJECT.
        assertEquals(HapticFeedbackConstants.CLOCK_TICK, HapticConstants.forCue(HapticCue.TICK, Build.VERSION_CODES.R))
        assertEquals(HapticFeedbackConstants.CLOCK_TICK, HapticConstants.forCue(HapticCue.TICK, Build.VERSION_CODES.TIRAMISU))
        assertEquals(HapticFeedbackConstants.CONFIRM, HapticConstants.forCue(HapticCue.CONFIRM, Build.VERSION_CODES.R))
        assertEquals(HapticFeedbackConstants.REJECT, HapticConstants.forCue(HapticCue.REJECT, Build.VERSION_CODES.R))
        assertEquals(HapticFeedbackConstants.LONG_PRESS, HapticConstants.forCue(HapticCue.LONG_PRESS, Build.VERSION_CODES.R))

        // Pre-API 30 fallbacks remain distinct.
        assertEquals(HapticFeedbackConstants.VIRTUAL_KEY, HapticConstants.forCue(HapticCue.CONFIRM, Build.VERSION_CODES.Q))
        assertEquals(HapticFeedbackConstants.LONG_PRESS, HapticConstants.forCue(HapticCue.REJECT, Build.VERSION_CODES.Q))
    }

    @Test
    fun platformPlayerTranslatesCueAndSwallowsCallbackErrors() {
        val played = mutableListOf<Int>()
        val player = PlatformHapticPlayer(Build.VERSION_CODES.UPSIDE_DOWN_CAKE) { constant ->
            played.add(constant)
            true
        }
        assertTrue(player.perform(HapticCue.TICK))
        assertTrue(player.perform(HapticCue.CONFIRM))
        assertTrue(player.perform(HapticCue.REJECT))
        assertEquals(
            listOf(
                HapticFeedbackConstants.SEGMENT_TICK,
                HapticFeedbackConstants.CONFIRM,
                HapticFeedbackConstants.REJECT,
            ),
            played,
        )

        val broken = PlatformHapticPlayer(Build.VERSION_CODES.R) { throw IllegalStateException("boom") }
        assertFalse(broken.perform(HapticCue.TICK))
    }

    @Test
    fun bridgePlaysValidCueFromSameOriginMainFrame() {
        val server = "https://intelligence.example.com"
        val played = mutableListOf<HapticCue>()
        val player = HapticPlayer { cue ->
            played.add(cue)
            true
        }

        assertTrue(Haptics.handleMessage(server, "https://intelligence.example.com", isMainFrame = true, raw = "tick", player = player))
        assertTrue(Haptics.handleMessage(server, "https://intelligence.example.com:443", isMainFrame = true, raw = "confirm", player = player))
        assertTrue(Haptics.handleMessage(server, "https://intelligence.example.com", isMainFrame = true, raw = "reject", player = player))
        assertTrue(Haptics.handleMessage(server, "https://intelligence.example.com", isMainFrame = true, raw = "long_press", player = player))

        assertEquals(listOf(HapticCue.TICK, HapticCue.CONFIRM, HapticCue.REJECT, HapticCue.LONG_PRESS), played)
    }

    @Test
    fun bridgeIgnoresIframesOtherOriginsAndUnknownCues() {
        val server = "https://intelligence.example.com"
        val played = mutableListOf<HapticCue>()
        val player = HapticPlayer { cue ->
            played.add(cue)
            true
        }

        // Iframes must never reach the bridge, even when same-origin.
        assertFalse(Haptics.handleMessage(server, "https://intelligence.example.com", isMainFrame = false, raw = "confirm", player = player))
        assertFalse(Haptics.handleMessage(server, "null", isMainFrame = false, raw = "tick", player = player))

        // Foreign origins, scheme/port mismatches, blank server, null origin.
        assertFalse(Haptics.handleMessage(server, "https://evil.example.com", isMainFrame = true, raw = "tick", player = player))
        assertFalse(Haptics.handleMessage(server, "http://intelligence.example.com", isMainFrame = true, raw = "tick", player = player))
        assertFalse(Haptics.handleMessage(server, "https://intelligence.example.com:8443", isMainFrame = true, raw = "tick", player = player))
        assertFalse(Haptics.handleMessage(server, null, isMainFrame = true, raw = "tick", player = player))
        assertFalse(Haptics.handleMessage("", "https://intelligence.example.com", isMainFrame = true, raw = "tick", player = player))

        // Unknown / malformed cue names.
        assertFalse(Haptics.handleMessage(server, "https://intelligence.example.com", isMainFrame = true, raw = "unknown", player = player))
        assertFalse(Haptics.handleMessage(server, "https://intelligence.example.com", isMainFrame = true, raw = "", player = player))
        assertFalse(Haptics.handleMessage(server, "https://intelligence.example.com", isMainFrame = true, raw = null, player = player))

        assertTrue(played.isEmpty())
    }
}
