package com.zachlatta.intelligence

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Test

/** The bots' characters in bubbles and notifications (Mascot, BotAvatarRenderer). */
class MascotTest {
    private fun event(shape: String = "", color: String = "", url: String = "/bots/alpha-bot?message=1") =
        SseParser.parseNotificationEvent(
            """{"id":1,"kind":"bot_reply","conversationId":"c-1","conversationTitle":"Alpha Bot","title":"Alpha Bot","body":"Hi",
                "url":"$url","botEmoji":"🧭","avatarShape":"$shape","avatarColor":"$color"}""",
        )!!

    // The same as the server's TestDefaultLook and the web's bots_next_mascot.test.tsx.
    @Test
    fun aSlugGivesTheCharacterTheServerGivesIt() {
        assertEquals(Mascot.Look("cloud", "coral"), Mascot.lookOf("", "", "alpha-bot"))
        assertEquals(Mascot.Look("cloud", "earth"), Mascot.lookOf("", "", "beta-bot"))
        assertEquals(Mascot.Look("drop", "amber"), Mascot.lookOf("", "", "helper"))
    }

    @Test
    fun aNoticeShowsTheCharacterTheServerSent() {
        assertEquals(Mascot.Look("flower", "pink"), BotAvatarRenderer.specFor(event("flower", "pink")).look)
        // One this app does not know yet (a newer server), or none (an older one): what the slug gives.
        assertEquals(Mascot.Look("cloud", "pink"), BotAvatarRenderer.specFor(event("hologram", "pink")).look)
        assertEquals(Mascot.Look("cloud", "coral"), BotAvatarRenderer.specFor(event()).look)
        // A workflow run's conversation is no bot's: it keeps its letter.
        assertNull(BotAvatarRenderer.specFor(event(url = "/workflow-runs/123")).look)
    }

    @Test
    fun aNoticeKeptForLaterKeepsItsCharacter() {
        val e = event("flower", "pink")
        val kept = PendingNotice(
            eventId = e.id, kind = e.kind, conversationId = e.conversationId, conversationTitle = e.conversationTitle,
            title = e.title, body = e.body, url = e.url, tag = e.tag, urgency = e.urgency, alertLevel = e.alertLevel,
            createdAtMs = 0L, receivedAtMs = 0L, awaitingMorningAlarm = false, avatarShape = e.avatarShape, avatarColor = e.avatarColor,
        )
        assertEquals("flower" to "pink", kept.toEvent().let { it.avatarShape to it.avatarColor })
    }

    @Test
    fun everyNameTheSlugCanGiveIsDrawn() {
        assertEquals(14, Mascot.SHAPES.size)
        assertEquals(11, Mascot.COLORS.size)
        for (n in 0 until 2000) {
            val look = Mascot.lookOf("", "", "bot-$n")
            assertNotNull(Mascot.SHAPES[look.shape])
            assertNotNull(Mascot.COLORS[look.color])
            check(look.color != "white" && look.color != "slate") // the primary bot's, and too quiet for a default
        }
    }
}
