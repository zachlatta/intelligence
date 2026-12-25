package com.zachlatta.intelligence

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

/** What counts as a person bringing a bot's chat to the front, and what does not. */
class ChatOpeningTest {
    private var at = 1_000_000L

    /** A window that has shown [chat] for a minute. */
    private fun openOn(chat: String?) = ChatOpening { at }.apply {
        created(byPerson = true)
        resumed()
        shown(chat)
        at += 60_000
    }

    private fun ChatOpening.leave(byPerson: Boolean) {
        if (byPerson) leaving()
        paused()
        stopped(toRebuild = false)
        at += 10_000
    }

    @Test
    fun aPageThatMovesByItselfIsNotAnOpening() {
        val w = openOn("bot-scout")
        for (page in listOf("bot-scout", null, "bot-scout", "bot-maple", "bot-scout")) assertNull(w.shown(page))
        assertNull("a touch in a chat that was there already", w.touched(at))
    }

    @Test
    fun aChoiceInThePageOpensItsOwnDestinationHoweverLateItComes() {
        for (waitMs in listOf(0L, 5_200L, 60_000L)) {
            val w = openOn(null)
            val chosen = at
            assertNull("not there yet", w.selected(null, "bot-scout", chosen))
            at += waitMs
            assertEquals(chosen, w.shown("bot-scout"))
            assertNull("once", w.shown("bot-scout"))
        }
    }

    @Test
    fun aChoiceToldOfAfterThePageMovedOpensIt() {
        val w = openOn("bot-maple")
        val chosen = at
        assertNull(w.shown("bot-scout"))
        assertEquals(chosen, w.selected("bot-maple", "bot-scout", chosen))
    }

    @Test
    fun aChoiceOfAnotherPageDoesNotOpenWhereARedirectGoes() {
        val w = openOn(null)
        w.selected(null, "bot-maple", at)
        assertNull("sent elsewhere", w.shown("bot-scout"))
        assertNull("the choice is over", w.shown("bot-maple"))

        w.selected("bot-maple", "bot-scout", at)
        w.selected("bot-maple", null, at) // the last choice counts
        assertNull(w.shown("bot-scout"))
    }

    @Test
    fun movingWithinTheSameChatIsNotAnOpening() {
        assertNull(openOn("bot-scout").selected("bot-scout", "bot-scout", at))
    }

    @Test
    fun aNewWindowAPersonMadeOpensTheChatItsFirstPageShows() {
        val w = ChatOpening { at }
        w.created(byPerson = true)
        w.resumed()
        val started = at
        at += 3_000
        assertEquals(started, w.shown("bot-scout"))
        assertNull(w.shown("bot-scout"))
    }

    @Test
    fun aNewWindowAnyAppCanMakeWaitsForATouch() {
        val w = ChatOpening { at }
        w.created(byPerson = false)
        w.resumed()
        assertNull(w.shown("bot-scout"))
        at += 3_000
        assertEquals("as of the touch", at, w.touched(at))
        assertNull(w.touched(at))
    }

    @Test
    fun aTouchConfirmsOnlyTheChatTheWindowCameBackTo() {
        val w = openOn(null)
        w.leave(byPerson = false)
        w.resumed()
        assertNull(w.shown(null))
        assertNull(w.touched(at))
        assertNull("the page then moves by itself", w.shown("bot-scout"))
        assertNull(w.touched(at))
    }

    @Test
    fun comingBackAfterLeavingIsAnOpening() {
        val w = openOn("bot-scout")
        w.leave(byPerson = true)
        w.resumed()
        assertEquals(at, w.shown("bot-scout"))
        assertNull(w.shown("bot-scout"))
    }

    @Test
    fun anotherAppThatStartsThisOneIsNoPersonComingBack() {
        val w = openOn("bot-scout")
        w.leave(byPerson = true)
        w.newIntent(byPerson = false)
        w.resumed()
        assertNull(w.shown("bot-scout"))
        assertNotNull("a touch in the chat is", w.touched(at))
    }

    @Test
    fun aNoticeOrShortcutIsAnOpeningAlsoWithoutLeaving() {
        val w = openOn("bot-scout")
        w.paused()
        w.newIntent(byPerson = true)
        w.resumed()
        assertEquals(at, w.shown("bot-scout"))
    }

    /** The screen went off and on, a call ended, or a bubble was covered or closed: Android tells them apart in nothing. */
    @Test
    fun aWindowThatWasStoppedWithoutLeavingWaitsForATouch() {
        val w = openOn("bot-scout")
        w.leave(byPerson = false)
        w.resumed()
        assertNull(w.shown("bot-scout"))
        assertEquals(at, w.touched(at))
    }

    @Test
    fun anAndroidDialogIsNotAnOpening() {
        for (leaving in listOf(true, false)) {
            val w = openOn("bot-scout")
            if (leaving) w.leaving()
            w.paused()
            w.resumed()
            assertNull(w.shown("bot-scout"))
            w.paused() // and another one, before any touch
            w.resumed()
            assertNull(w.shown("bot-scout"))
            assertNotNull(w.touched(at))
        }
    }

    @Test
    fun comingBackThroughTheRecentAppsIsAnOpeningUnlessTheWindowPaused() {
        val w = openOn("bot-scout")
        w.topLost()
        assertTrue(w.topRegained())
        assertEquals(at, w.shown("bot-scout"))
        w.topLost()
        w.paused()
        w.resumed()
        assertFalse(w.topRegained())
        assertNull(w.shown("bot-scout"))
    }

    @Test
    fun aWindowBuiltAnewOpensOnlyWhenAPersonHadLeftIt() {
        fun anew(inPlace: Boolean, left: Boolean) = ChatOpening { at }.apply {
            recreated(rebuiltInPlace = inPlace, leftByPerson = left)
            resumed()
        }
        assertNotNull(anew(inPlace = false, left = true).shown("bot-scout"))
        anew(inPlace = false, left = false).let {
            assertNull(it.shown("bot-scout"))
            assertNotNull(it.touched(at))
        }
        for (left in listOf(false, true)) anew(inPlace = true, left = left).let {
            assertNull("the chat was in front all along", it.shown("bot-scout"))
            assertNotNull("nor does it lose that no one was seen there yet", it.touched(at))
        }
    }

    @Test
    fun whatIsKeptForAWindowThatIsBuiltAnew() {
        val w = openOn("bot-scout")
        w.leave(byPerson = true)
        assertTrue(w.leftByPerson)
        assertFalse(w.isRebuilt)
        w.resumed()
        assertFalse(w.leftByPerson)
        w.stopped(toRebuild = true)
        assertTrue(w.isRebuilt)
    }

    // What the page tells.

    private fun parse(raw: String?, origin: String = "https://example.com", mainFrame: Boolean = true) =
        PageSelections.parse("https://example.com", origin, mainFrame, raw)

    @Test
    fun onlyTheServersOwnPageTellsOfAChoice() {
        val raw = """{"from":"https://example.com/bots","to":"https://example.com/bots/scout","x":0.5,"y":1.25,"ageMs":120.7,"sentAtMs":9000}"""
        val said = PageSelection("https://example.com/bots", "https://example.com/bots/scout", PageInput.Tap(0.5f, 1.25f), 120, 9_000)
        assertEquals(said, parse(raw))
        assertEquals(said.copy(input = PageInput.Key), parse(raw.replace(""""x":0.5,"y":1.25,""", "")))
        assertEquals("30 ms on its way", 50_000L - 30 - 120, said.doneAt(nowUptimeMs = 50_000, nowMs = 9_030))
        assertNull(parse(raw, origin = "https://other.example"))
        assertNull(parse(raw, mainFrame = false))
        assertNull(parse(raw.replace("https://example.com/bots/scout", "https://other.example/bots/scout")))
        for (bad in listOf(null, "", "tick", "{}", """{"from":"a","to":"b"}""", raw.replace("120.7", "null"), raw.replace(",\"sentAtMs\":9000", ""))) assertNull(bad, parse(bad))
    }

    @Test
    fun aBotsDocumentIsNotItsChat() {
        val s = "https://example.com"
        for (chat in listOf("/bots/scout", "/bots/scout/", "/bots/scout?thread=t1", "/bots/scout#pages", "/bots/scout/pages")) {
            assertEquals(chat, "bot-scout", UrlNormalizer.chatFromUrl(s + chat))
        }
        assertEquals("workflow-r1", UrlNormalizer.chatFromUrl("$s/workflow-runs/r1"))
        for (page in listOf("/bots/scout/pages/example", "/bots/channels", "/bots/channels/general/t1", "/bots", "/login", "")) assertNull(page, UrlNormalizer.chatFromUrl(s + page))
        assertEquals("the bot is still the same", "bot-scout", UrlNormalizer.conversationIdFromUrl("$s/bots/scout/pages/example"))
    }
}
