package com.zachlatta.intelligence

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.time.Instant

/**
 * What counts as a person bringing a bot's chat to the front, and what does not. The order of calls is
 * what Android 16 sends (`adb logcat -b events`, wm_on_*).
 */
class ChatOpeningTest {
    private var at = Instant.parse("2026-12-24T10:00:00Z")
    private var uptime = 1_000_000L
    private val wake = ScreenWake { uptime }
    private fun window(isBubble: Boolean = false) = ChatOpening(isBubble, { at }, wake::explainsNow)

    private fun passes(ms: Long) {
        at = at.plusMillis(ms)
        uptime += ms
    }

    /** A window that has shown [chat] for a minute. */
    private fun openOn(chat: String?, isBubble: Boolean = false): ChatOpening = window(isBubble).apply {
        created(recreated = false)
        resumed()
        shown(chat)
        passes(60_000)
    }

    private fun ChatOpening.leave(byPerson: Boolean) {
        if (byPerson) leaving()
        paused()
        stopped()
        passes(10_000)
    }

    @Test
    fun aReloadARedirectAndARebuiltPageAreNotAnOpening() {
        val w = openOn("bot-scout")
        assertNull("reload", w.shown("bot-scout"))
        assertNull("sent to the sign-in page", w.shown(null))
        assertNull("and back", w.shown("bot-scout"))
        assertNull("a script goes to another bot", w.shown("bot-maple"))
        assertNull("and back", w.shown("bot-scout"))
    }

    @Test
    fun aReloadRightAfterATouchInTheSameChatIsNotAnOpening() {
        val w = openOn("bot-scout")
        assertNull(w.touched())
        assertNull(w.shown("bot-scout"))
    }

    @Test
    fun goingToTheChatByATapInThePageIsAnOpeningAtTheTap() {
        for (from in listOf(null, "bot-maple")) {
            val w = openOn(from)
            w.touched()
            val tapped = at
            passes(800)
            assertEquals(tapped, w.shown("bot-scout"))
            assertNull("one tap opens one chat", w.shown("bot-maple"))
        }
    }

    @Test
    fun aPageThatMovesLongAfterATouchIsNotAnOpening() {
        val w = openOn("bot-maple")
        w.touched()
        passes(10_000)
        assertNull(w.shown("bot-scout"))
    }

    @Test
    fun startingTheAppOpensTheChatItsFirstPageShowsAndNoLaterOne() {
        val w = window()
        w.created(recreated = false)
        w.resumed()
        val started = at
        passes(3_000)
        assertEquals(started, w.shown("bot-scout"))
        assertNull(w.shown("bot-scout"))

        val list = window()
        list.created(recreated = false)
        list.resumed()
        assertNull(list.shown(null))
        assertNull("the list then moves to a chat by itself", list.shown("bot-scout"))
    }

    @Test
    fun comingBackFromAnotherAppIsAnOpening() {
        val w = openOn("bot-scout")
        w.leave(byPerson = true)
        w.resumed()
        assertEquals(at, w.shown("bot-scout"))
        assertNull(w.shown("bot-scout"))
    }

    @Test
    fun comingBackBeforeAndroidStoppedTheWindowIsAnOpening() {
        val w = openOn("bot-scout")
        w.leaving()
        w.paused()
        passes(900)
        w.newIntent()
        w.resumed()
        assertNotNull(w.shown("bot-scout"))
    }

    @Test
    fun aBubbleTappedOpenIsAnOpeningAlsoRightAfterItWasClosed() {
        val w = openOn("bot-scout", isBubble = true)
        w.topLost()
        w.paused()
        w.stopped() // closing a bubble is no "user leaving" for Android
        passes(1_000)
        w.resumed()
        assertNotNull(w.shown("bot-scout"))
    }

    @Test
    fun aBubbleTappedOpenAfterTheUnlockIsAnOpening() {
        val w = openOn("bot-scout", isBubble = true)
        w.leave(byPerson = false)
        wake.wentOff()
        passes(60_000)
        wake.cameOn(isLocked = true)
        passes(5_000)
        wake.unlocked()
        passes(2_000)
        w.resumed()
        assertNotNull(w.shown("bot-scout"))
    }

    @Test
    fun comingBackThroughTheRecentAppsIsAnOpening() {
        val w = openOn("bot-scout")
        w.topLost()
        passes(2_000)
        w.topRegained()
        assertEquals(at, w.shown("bot-scout"))
    }

    @Test
    fun aWindowThatOnlyPausedIsNotAnOpening() {
        val w = openOn("bot-scout")
        w.topLost()
        w.paused()
        passes(1_000)
        w.resumed()
        w.topRegained()
        assertNull(w.shown("bot-scout"))
    }

    /** With no lock screen Android shows the window before it says that the screen is on. */
    @Test
    fun theScreenTurningOnIsNotAnOpeningWithoutALockScreen() {
        val w = openOn("bot-scout")
        w.leave(byPerson = false)
        wake.wentOff()
        passes(60_000)
        w.resumed()
        w.topRegained()
        assertNull(w.shown("bot-scout"))
        wake.cameOn(isLocked = false)
        passes(100)
        assertNull(w.shown("bot-scout"))
    }

    @Test
    fun theScreenTurningOnIsNotAnOpeningWhenAndroidSaysSoFirst() {
        val w = openOn("bot-scout")
        w.leave(byPerson = false)
        wake.wentOff()
        passes(60_000)
        wake.cameOn(isLocked = false)
        passes(300)
        w.resumed()
        assertNull(w.shown("bot-scout"))
    }

    @Test
    fun unlockingKeepsItSoundingUntilTheChatIsTouched() {
        val w = openOn("bot-scout")
        w.leave(byPerson = false)
        wake.wentOff()
        passes(60_000)
        wake.cameOn(isLocked = true)
        passes(8_000)
        w.resumed() // the lock screen goes; Android says so a moment later
        val shownAt = at
        assertNull(w.shown("bot-scout"))
        wake.unlocked()
        assertNull(w.shown("bot-scout"))
        passes(2_000)
        assertEquals("the first touch opens it, as of when it came to the front", shownAt, w.touched())
        assertNull(w.touched())
    }

    @Test
    fun aWindowBuiltAnewInPlaceIsNotAnOpening() {
        val w = window()
        w.created(recreated = true, byConfiguration = true)
        w.resumed()
        assertNull("the theme or text size changed", w.shown("bot-scout"))
        assertNull(w.touched())
    }

    @Test
    fun aWindowAndroidHadDroppedIsAnOpeningOnlyWhenAPersonComesBack() {
        val back = window()
        back.created(recreated = true, leftByPerson = true)
        back.resumed()
        assertNotNull(back.shown("bot-scout"))

        wake.wentOff()
        val woke = window()
        woke.created(recreated = true)
        woke.resumed()
        assertNull(woke.shown("bot-scout"))
        assertNotNull(woke.touched())
    }

    @Test
    fun whetherAPersonLeftIsKeptForAWindowAndroidDrops() {
        val w = openOn("bot-scout")
        assertFalse(w.leftByPerson)
        w.leaving()
        w.paused()
        w.stopped()
        assertTrue(w.leftByPerson)
        w.resumed()
        assertFalse(w.leftByPerson)
    }

    /** A phone call covers the app and ends by itself: Android then calls it no leaving. */
    @Test
    fun aWindowThatWasCoveredWaitsForATouch() {
        val w = openOn("bot-scout")
        w.leave(byPerson = false)
        w.resumed()
        assertNull(w.shown("bot-scout"))
        assertEquals(at, w.touched())
    }

    @Test
    fun aDialogOfAndroidThatClosesByItselfIsNotAnOpening() {
        val w = openOn("bot-scout")
        w.leaving()
        w.paused()
        w.resumed()
        assertNull(w.shown("bot-scout"))
        assertNotNull("but a touch after it is", w.touched())
    }

    @Test
    fun aRedirectAwayAndBackRightAfterATouchIsNotAnOpening() {
        val w = openOn("bot-scout")
        w.touched()
        assertNull(w.shown(null))
        assertNull(w.shown("bot-scout"))
    }
}
