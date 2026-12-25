package com.zachlatta.intelligence

import android.app.NotificationManager
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.time.Instant
import java.time.ZoneId

class BubblePolicyTest {

    private fun botEvent(
        id: Long = 1L,
        botId: String = "00000000-0000-0000-0000-000000000001",
        slug: String = "alpha-bot",
        name: String = "Alpha Bot",
        emoji: String = "🧭",
        urgency: String = "normal",
        alertLevel: String = "",
        kind: String = if (urgency == "normal") "bot_reply" else "bot_alert",
        body: String = "Hello from bot",
        createdAtMs: Long = Instant.parse("2026-12-23T15:00:00Z").toEpochMilli(),
    ) = NotificationEvent(
        id = id,
        kind = kind,
        conversationId = "bot-$botId",
        conversationTitle = name,
        title = name,
        body = body,
        url = "/bots/$slug?message=$id",
        tag = "bot-$botId",
        urgency = urgency,
        alertLevel = alertLevel,
        createdAtMs = createdAtMs,
        botEmoji = emoji,
    )

    private fun workflowEvent() = NotificationEvent(
        id = 10L,
        kind = "workflow_ask",
        conversationId = "workflow-abc",
        conversationTitle = "Deploy fix",
        title = "Deploy fix needs you",
        body = "Approve?",
        url = "/workflow-runs/abc",
        tag = "workflow-abc",
        urgency = "normal",
    )

    // --- Bot conversation classification & legacy shortcut pruning ---

    @Test
    fun onlyBotNoticesAreTreatedAsBotConversations() {
        assertTrue(BubblePolicy.isBotConversation(botEvent()))
        assertTrue(
            BubblePolicy.isBotConversation(
                NotificationEvent(
                    id = 2,
                    kind = "custom",
                    conversationId = "custom-1",
                    conversationTitle = "Helper",
                    title = "Helper",
                    body = "Hi",
                    url = "/bots/helper",
                    tag = "custom-1",
                ),
            ),
        )
        assertFalse(BubblePolicy.isBotConversation(workflowEvent()))
        assertFalse(
            BubblePolicy.isBotConversation(
                NotificationEvent(
                    id = 3,
                    kind = "host_alert",
                    conversationId = "host-box-1",
                    conversationTitle = "box-1",
                    title = "box-1 offline",
                    body = "Disconnected",
                    url = "/hosts",
                    tag = "host-box-1",
                ),
            ),
        )
    }

    @Test
    fun legacyShortcutPruningKeepsBotAndSettingsShortcuts() {
        assertTrue(BubblePolicy.isBotShortcutId("bot-00000000-0000-0000-0000-000000000001"))
        assertFalse(BubblePolicy.isLegacyShortcutId("bot-00000000-0000-0000-0000-000000000001"))
        assertFalse(BubblePolicy.isLegacyShortcutId("settings"))

        assertTrue(BubblePolicy.isLegacyShortcutId("grimm-123"))
        assertTrue(BubblePolicy.isLegacyShortcutId("workflow-abc"))
        assertTrue(BubblePolicy.isLegacyShortcutId("bot-"))
        assertTrue(BubblePolicy.isLegacyShortcutId(""))
    }

    // --- One conversation per bot; ordinary/urgent never replace, silence, or hide unread higher level ---

    @Test
    fun ordinaryAloneAttachesBubbleOnConversationsChannel() {
        val ev = botEvent(urgency = "normal")
        val plan = BubblePolicy.planBotNotification(
            event = ev,
            isVisibleInMain = false,
            isVisibleInBubble = false,
            activeNormal = false,
            activeUrgent = false,
            activeEmergency = false,
            activeBubbleHostId = null,
        )
        assertFalse(plan.suppress)
        assertEquals(ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.NORMAL), plan.postNotificationId)
        assertEquals(ConversationNotifier.CHANNEL_CONVERSATIONS, plan.channelId)
        assertTrue(plan.attachBubble)
        assertNull(plan.cancelBeforePostingId)
    }

    @Test
    fun urgentAloneAttachesBubbleOnUrgentAlarmChannel() {
        val ev = botEvent(urgency = "urgent")
        val plan = BubblePolicy.planBotNotification(
            event = ev,
            isVisibleInMain = false,
            isVisibleInBubble = false,
            activeNormal = false,
            activeUrgent = false,
            activeEmergency = false,
            activeBubbleHostId = null,
        )
        assertFalse(plan.suppress)
        assertEquals(ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.URGENT), plan.postNotificationId)
        assertEquals(ConversationNotifier.CHANNEL_URGENT_ALARM, plan.channelId)
        assertTrue(plan.attachBubble)
        assertNull(plan.cancelBeforePostingId)
    }

    @Test
    fun ordinaryAfterUnreadUrgentNeverReplacesSilencesOrHidesUrgentOrCreatesSecondBubble() {
        val ev = botEvent(urgency = "normal", body = "Ordinary follow-up")
        val normalId = ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.NORMAL)
        val urgentId = ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.URGENT)

        val plan = BubblePolicy.planBotNotification(
            event = ev,
            isVisibleInMain = false,
            isVisibleInBubble = false,
            activeNormal = false,
            activeUrgent = true,
            activeEmergency = false,
            activeBubbleHostId = urgentId,
        )

        assertFalse(plan.suppress)
        assertEquals(normalId, plan.postNotificationId)
        assertTrue("must use separate notification id from urgent", plan.postNotificationId != urgentId)
        assertEquals(ConversationNotifier.CHANNEL_CONVERSATIONS, plan.channelId)
        assertFalse("must NOT attach a second bubble while urgent owns the bot's bubble", plan.attachBubble)
        assertNull("must NEVER cancel or replace the unread urgent notification", plan.cancelBeforePostingId)
    }

    @Test
    fun ordinaryAndUrgentAfterUnreadEmergencyNeverReplaceHideOrDuplicateEmergencyBubble() {
        val normalEv = botEvent(id = 20L, urgency = "normal", body = "Ordinary follow-up")
        val urgentEv = botEvent(id = 21L, urgency = "urgent", body = "Urgent follow-up")
        val normalId = ConversationNotifier.notificationIdFor(normalEv.conversationId, AlertLevel.NORMAL)
        val urgentId = ConversationNotifier.notificationIdFor(urgentEv.conversationId, AlertLevel.URGENT)
        val emergencyId = ConversationNotifier.notificationIdFor(urgentEv.conversationId, AlertLevel.EMERGENCY)

        val normalPlan = BubblePolicy.planBotNotification(
            event = normalEv,
            isVisibleInMain = false,
            isVisibleInBubble = false,
            activeNormal = false,
            activeUrgent = false,
            activeEmergency = true,
            activeBubbleHostId = emergencyId,
        )
        assertFalse(normalPlan.suppress)
        assertEquals(normalId, normalPlan.postNotificationId)
        assertFalse("ordinary must NOT create a second bubble while emergency owns it", normalPlan.attachBubble)
        assertNull("ordinary must NEVER cancel unread emergency", normalPlan.cancelBeforePostingId)

        val urgentPlan = BubblePolicy.planBotNotification(
            event = urgentEv,
            isVisibleInMain = false,
            isVisibleInBubble = false,
            activeNormal = false,
            activeUrgent = false,
            activeEmergency = true,
            activeBubbleHostId = emergencyId,
        )
        assertFalse(urgentPlan.suppress)
        assertEquals(urgentId, urgentPlan.postNotificationId)
        assertFalse("urgent must NOT create a second bubble while emergency owns it", urgentPlan.attachBubble)
        assertNull("urgent must NEVER cancel unread emergency", urgentPlan.cancelBeforePostingId)
    }

    @Test
    fun ordinaryAfterUnreadUrgentWhoseBubbleWasDismissedStillBubblesWithoutTouchingUrgent() {
        val ev = botEvent(urgency = "normal", body = "Ordinary follow-up")
        val normalId = ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.NORMAL)
        val urgentId = ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.URGENT)

        val plan = BubblePolicy.planBotNotification(
            event = ev,
            isVisibleInMain = false,
            isVisibleInBubble = false,
            activeNormal = false,
            activeUrgent = true,
            activeEmergency = false,
            activeBubbleHostId = null,
        )

        assertFalse(plan.suppress)
        assertEquals(normalId, plan.postNotificationId)
        assertTrue(plan.postNotificationId != urgentId)
        assertTrue("when no bubble is currently hosted, ordinary can bubble without touching urgent", plan.attachBubble)
        assertNull("must NEVER cancel the unread urgent notification", plan.cancelBeforePostingId)
    }

    @Test
    fun urgentAndEmergencyAfterOrdinaryDemoteOrdinaryToSilentShadeKeepingBothVisible() {
        val urgentEv = botEvent(id = 15L, urgency = "urgent", body = "Service down!")
        val emergencyEv = botEvent(id = 16L, urgency = "urgent", alertLevel = "emergency", body = "Database down!")
        val normalId = ConversationNotifier.notificationIdFor(urgentEv.conversationId, AlertLevel.NORMAL)
        val urgentId = ConversationNotifier.notificationIdFor(urgentEv.conversationId, AlertLevel.URGENT)
        val emergencyId = ConversationNotifier.notificationIdFor(emergencyEv.conversationId, AlertLevel.EMERGENCY)

        val urgentPlan = BubblePolicy.planBotNotification(
            event = urgentEv,
            isVisibleInMain = false,
            isVisibleInBubble = false,
            activeNormal = true,
            activeUrgent = false,
            activeEmergency = false,
            activeBubbleHostId = normalId,
        )
        assertFalse(urgentPlan.suppress)
        assertEquals(urgentId, urgentPlan.postNotificationId)
        assertEquals(ConversationNotifier.CHANNEL_URGENT_ALARM, urgentPlan.channelId)
        assertTrue(urgentPlan.attachBubble)
        assertNull("must NOT delete unread ordinary notice from shade", urgentPlan.cancelBeforePostingId)
        assertEquals(
            "must demote unread ordinary notice to silent non-bubble shade notice",
            normalId,
            urgentPlan.demoteToShadeWithoutBubbleId,
        )

        val emergencyPlan = BubblePolicy.planBotNotification(
            event = emergencyEv,
            isVisibleInMain = false,
            isVisibleInBubble = false,
            activeNormal = true,
            activeUrgent = false,
            activeEmergency = false,
            activeBubbleHostId = normalId,
        )
        assertFalse(emergencyPlan.suppress)
        assertEquals(emergencyId, emergencyPlan.postNotificationId)
        assertEquals(ConversationNotifier.CHANNEL_EMERGENCY_ALARM, emergencyPlan.channelId)
        assertTrue(emergencyPlan.attachBubble)
        assertNull("must NOT delete unread ordinary notice from shade", emergencyPlan.cancelBeforePostingId)
        assertEquals(
            "must demote unread ordinary notice to silent non-bubble shade notice",
            normalId,
            emergencyPlan.demoteToShadeWithoutBubbleId,
        )
    }

    // --- Visibility & suppression rules (per-window + emergency bypass) ---

    @Test
    fun ordinaryAndUrgentAreSuppressedWhenChatVisibleInMainOrOpenBubble() {
        val normal = botEvent(urgency = "normal")
        val urgent = botEvent(urgency = "urgent")

        for (ev in listOf(normal, urgent)) {
            assertTrue(
                BubblePolicy.planBotNotification(
                    event = ev,
                    isVisibleInMain = true,
                    isVisibleInBubble = false,
                    activeNormal = false,
                    activeUrgent = false,
                    activeEmergency = false,
                    activeBubbleHostId = null,
                ).suppress,
            )
            assertTrue(
                BubblePolicy.planBotNotification(
                    event = ev,
                    isVisibleInMain = false,
                    isVisibleInBubble = true,
                    activeNormal = false,
                    activeUrgent = false,
                    activeEmergency = false,
                    activeBubbleHostId = ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.NORMAL),
                ).suppress,
            )
        }
    }

    @Test
    fun emergencyBypassesSuppressionEvenWhenVisibleInMainOrOpenBubble() {
        val emergency = botEvent(urgency = "urgent", alertLevel = "emergency", body = "Wake up now")
        val emergencyId = ConversationNotifier.notificationIdFor(emergency.conversationId, AlertLevel.EMERGENCY)
        val normalId = ConversationNotifier.notificationIdFor(emergency.conversationId, AlertLevel.NORMAL)

        // Visible in MainActivity -> still sounds and posts.
        val inMain = BubblePolicy.planBotNotification(
            event = emergency,
            isVisibleInMain = true,
            isVisibleInBubble = false,
            activeNormal = false,
            activeUrgent = false,
            activeEmergency = false,
            activeBubbleHostId = null,
        )
        assertFalse(inMain.suppress)
        assertEquals(emergencyId, inMain.postNotificationId)
        assertEquals(ConversationNotifier.CHANNEL_EMERGENCY_ALARM, inMain.channelId)

        // Visible in an open bubble owned by a different notice -> still sounds and posts,
        // without spawning a duplicate bubble.
        val inBubble = BubblePolicy.planBotNotification(
            event = emergency,
            isVisibleInMain = false,
            isVisibleInBubble = true,
            activeNormal = true,
            activeUrgent = false,
            activeEmergency = false,
            activeBubbleHostId = normalId,
        )
        assertFalse(inBubble.suppress)
        assertEquals(emergencyId, inBubble.postNotificationId)
        assertEquals(ConversationNotifier.CHANNEL_EMERGENCY_ALARM, inBubble.channelId)
        assertFalse("must not disturb or duplicate the currently open bubble", inBubble.attachBubble)
        assertNull(inBubble.cancelBeforePostingId)
    }

    @Test
    fun secondEmergencyKeepsOpenEmergencyBubbleAliveWhileSounding() {
        val emergency2 = botEvent(id = 42L, urgency = "urgent", alertLevel = "emergency", body = "Second emergency!")
        val emergencyId = ConversationNotifier.notificationIdFor(emergency2.conversationId, AlertLevel.EMERGENCY)

        // Emergency #1 is currently hosting the open bubble on screen; emergency #2 updates the same
        // emergencyId and MUST keep attachBubble = true so Android does not strip FLAG_BUBBLE and
        // close the bubble while the user is reading or typing in it.
        val plan = BubblePolicy.planBotNotification(
            event = emergency2,
            isVisibleInMain = false,
            isVisibleInBubble = true,
            activeNormal = false,
            activeUrgent = false,
            activeEmergency = true,
            activeBubbleHostId = emergencyId,
        )
        assertFalse(plan.suppress)
        assertEquals(emergencyId, plan.postNotificationId)
        assertEquals(ConversationNotifier.CHANNEL_EMERGENCY_ALARM, plan.channelId)
        assertTrue("must preserve BubbleMetadata when updating the open emergency bubble's own id", plan.attachBubble)
        assertNull(plan.cancelBeforePostingId)
    }

    @Test
    fun silenceRepostKeepsUrgentAndEmergencyTextAfterLowerPriorityMessages() {
        val urgentEntry = BubblePolicy.BubbleMessageEntry(
            text = "Urgent outage alert",
            timestampMs = 1_000L,
            senderName = "Alpha Bot",
            level = AlertLevel.URGENT,
        )
        val ordinaryEntry = BubblePolicy.BubbleMessageEntry(
            text = "Ordinary follow-up reply",
            timestampMs = 2_000L,
            senderName = "Alpha Bot",
            level = AlertLevel.NORMAL,
        )

        // 1. urgent -> ordinary -> silenceAlarm: urgent notice keeps its own text last, no duplicate.
        val urgentMsgs = BubblePolicy.messagesForStyle(
            history = listOf(urgentEntry, ordinaryEntry),
            noticeLevel = AlertLevel.URGENT,
            noticeBody = "Urgent outage alert",
            noticeTimestampMs = 1_000L,
            senderName = "Alpha Bot",
        )
        assertEquals(listOf("Urgent outage alert"), urgentMsgs.map { it.text })

        // 2. emergency -> ordinary -> silenceAlarm: emergency notice keeps its own text last.
        val emergencyEntry = BubblePolicy.BubbleMessageEntry(
            text = "Emergency database down",
            timestampMs = 3_000L,
            senderName = "Alpha Bot",
            level = AlertLevel.EMERGENCY,
        )
        val emergencyAfterOrdinary = BubblePolicy.messagesForStyle(
            history = listOf(emergencyEntry, ordinaryEntry),
            noticeLevel = AlertLevel.EMERGENCY,
            noticeBody = "Emergency database down",
            noticeTimestampMs = 3_000L,
            senderName = "Alpha Bot",
        )
        assertEquals(listOf("Emergency database down"), emergencyAfterOrdinary.map { it.text })

        // 3. emergency -> urgent -> silenceAlarm: emergency notice keeps its own text last.
        val emergencyAfterUrgent = BubblePolicy.messagesForStyle(
            history = listOf(emergencyEntry, urgentEntry),
            noticeLevel = AlertLevel.EMERGENCY,
            noticeBody = "Emergency database down",
            noticeTimestampMs = 3_000L,
            senderName = "Alpha Bot",
        )
        assertEquals(listOf("Emergency database down"), emergencyAfterUrgent.map { it.text })
    }

    @Test
    fun perWindowTrackerSeparatesMainAndBubbleWindowsAndAliases() {
        ActiveConversationTracker.resetForTest()
        ActiveConversationTracker.registerBotAlias("bot-uuid-1", "bot-alpha")

        // Bubble 1 opens for Alpha Bot.
        ActiveConversationTracker.setWindowVisible("bubble-1", setOf("bot-uuid-1", "bot-alpha"), isBubble = true)
        assertTrue(ActiveConversationTracker.isAnyConversationVisible(listOf("bot-uuid-1")))
        assertTrue(ActiveConversationTracker.isAnyConversationVisible(listOf("bot-alpha")))
        assertTrue(ActiveConversationTracker.isAnyConversationVisibleInBubble(listOf("bot-uuid-1")))
        assertFalse(ActiveConversationTracker.isAnyConversationVisibleInMain(listOf("bot-uuid-1")))

        // Another bot is NOT visible.
        assertFalse(ActiveConversationTracker.isAnyConversationVisible(listOf("bot-uuid-2", "bot-beta")))

        // Bubble 1 collapses (onPause clears its window) -> no longer visible!
        ActiveConversationTracker.clearVisible("bubble-1")
        assertFalse(ActiveConversationTracker.isAnyConversationVisible(listOf("bot-uuid-1")))
        assertFalse(ActiveConversationTracker.isAnyConversationVisibleInBubble(listOf("bot-uuid-1")))

        // MainActivity opens /bots/alpha (only knows slug "bot-alpha") -> alias resolves to bot-uuid-1!
        ActiveConversationTracker.setWindowVisible(
            "main",
            ActiveConversationTracker.aliasesFor("bot-alpha"),
            isBubble = false,
        )
        assertTrue(ActiveConversationTracker.isAnyConversationVisibleInMain(listOf("bot-uuid-1")))
        assertFalse(ActiveConversationTracker.isAnyConversationVisibleInBubble(listOf("bot-uuid-1")))

        ActiveConversationTracker.resetForTest()
    }

    // --- Bubbles off & settings line ---

    @Test
    fun bubbleSettingsSummaryCoversAllSystemAndAppStates() {
        val globalOff = BubblePolicy.describeBubbleSettings(
            sdkInt = 36,
            bubblesEnabledSystem = false,
            bubblePreference = NotificationManager.BUBBLE_PREFERENCE_ALL,
        )
        assertTrue(globalOff.contains("off", ignoreCase = true))

        val appNone = BubblePolicy.describeBubbleSettings(
            sdkInt = 36,
            bubblesEnabledSystem = true,
            bubblePreference = NotificationManager.BUBBLE_PREFERENCE_NONE,
        )
        assertTrue(appNone.contains("off", ignoreCase = true))

        val appSelected = BubblePolicy.describeBubbleSettings(
            sdkInt = 36,
            bubblesEnabledSystem = true,
            bubblePreference = NotificationManager.BUBBLE_PREFERENCE_SELECTED,
        )
        assertTrue(appSelected.contains("selected", ignoreCase = true))

        val appAll = BubblePolicy.describeBubbleSettings(
            sdkInt = 36,
            bubblesEnabledSystem = true,
            bubblePreference = NotificationManager.BUBBLE_PREFERENCE_ALL,
        )
        assertTrue(appAll.contains("enabled", ignoreCase = true))
    }

    // --- Bot avatar matching /bots (emoji, letter fallback, FNV-1a tone) ---

    @Test
    fun botAvatarMatchesWebLogic() {
        assertEquals("🧭", BotAvatarRenderer.avatarGlyph(" 🧭 ", "Alpha Bot"))
        assertEquals("A", BotAvatarRenderer.avatarGlyph("", "alpha bot"))
        assertEquals("?", BotAvatarRenderer.avatarGlyph("", "   "))
        assertEquals("alpha-bot", BotAvatarRenderer.slugFromBotUrl("/bots/alpha-bot?message=12"))
        assertEquals("alpha-bot", BotAvatarRenderer.slugFromBotUrl("https://example.com/bots/alpha-bot"))
        assertNull(BotAvatarRenderer.slugFromBotUrl("/workflow-runs/123"))

        // FNV-1a 32-bit mod 8 pinned to the same values /bots computes in Go (TestNotificationStreamHydratesBotAvatarFields).
        assertEquals(3, BotAvatarRenderer.toneForSlug("alpha-bot"))
        assertEquals(7, BotAvatarRenderer.toneForSlug("beta-bot"))
        assertEquals(5, BotAvatarRenderer.toneForSlug("helper"))

        val spec = BotAvatarRenderer.specFor(botEvent(slug = "alpha-bot", name = "Alpha Bot", emoji = "🧭"))
        assertEquals("🧭", spec.glyph)
        assertEquals(3, spec.tone)

        // Explicit server avatarTone overrides slug computation.
        val withServerTone = BotAvatarRenderer.specFor(botEvent(emoji = "").copy(avatarTone = 5))
        assertEquals("A", withServerTone.glyph)
        assertEquals(5, withServerTone.tone)
    }

    // --- SSE parser handles botEmoji, avatarTone, alertLevel, and eventIds conversation_read ---

    @Test
    fun sseParserParsesBotAvatarAlertLevelAndEventIdReadSync() {
        val ev = SseParser.parseNotificationEvent(
            """{"id":55,"kind":"bot_alert","conversationId":"bot-1","conversationTitle":"Alpha Bot","title":"Alpha Bot: Alert","body":"Check now","url":"/bots/alpha-bot?message=55","urgency":"urgent","alertLevel":"emergency","botEmoji":"🧭","avatarTone":3,"createdAt":"2026-12-23T20:00:00Z"}""",
        )
        assertNotNull(ev)
        assertEquals("🧭", ev!!.botEmoji)
        assertEquals(3, ev.avatarTone)
        assertEquals("emergency", ev.alertLevel)
        assertTrue(BubblePolicy.isEmergency(ev))
        assertTrue(ev.createdAtMs > 0L)

        // Older server without bot avatar fields still parses cleanly.
        val legacy = SseParser.parseNotificationEvent(
            """{"id":56,"kind":"bot_reply","conversationId":"bot-1","conversationTitle":"Alpha Bot","title":"Alpha Bot","body":"Hi","url":"/bots/alpha-bot"}""",
        )
        assertNotNull(legacy)
        assertEquals("", legacy!!.botEmoji)
        assertNull(legacy.avatarTone)
        assertEquals("", legacy.alertLevel)

        // Single conversation_read format using eventIds (from notification_event_reads).
        val read = SseParser.parseConversationReadEvent(
            """{"conversationId":"bot-1","eventIds":[55,56]}""",
        )
        assertNotNull(read)
        assertEquals("bot-1", read!!.conversationId)
        assertEquals(setOf(55L, 56L), read.eventIds)
    }

    // --- Ordinary message updates bubble after urgent was already read in the bubble ---

    @Test
    fun ordinaryMessageUpdatesBubbleAfterUrgentWasReadInBubble() {
        val ev = botEvent(urgency = "normal", body = "New ordinary after reading urgent")
        val normalId = ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.NORMAL)
        val urgentId = ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.URGENT)

        val plan = BubblePolicy.planBotNotification(
            event = ev,
            isVisibleInMain = false,
            isVisibleInBubble = false,
            activeNormal = false,
            activeUrgent = true,
            activeUrgentUnread = false, // urgent was opened & read in bubble, then collapsed
            activeEmergency = false,
            activeEmergencyUnread = false,
            activeBubbleHostId = urgentId,
        )

        assertFalse(plan.suppress)
        assertEquals(normalId, plan.postNotificationId)
        assertEquals(ConversationNotifier.CHANNEL_CONVERSATIONS, plan.channelId)
        assertTrue("ordinary message must attach to bubble once urgent was read", plan.attachBubble)
        assertEquals("already-read collapsed urgent host is replaced cleanly by ordinary bubble", urgentId, plan.cancelBeforePostingId)
    }

    // --- Dismissed urgent bubble (still in shade without FLAG_BUBBLE) is NOT treated as active bubble host ---

    @Test
    fun dismissedUrgentBubbleInShadeAllowsLaterOrdinaryToBubbleWithoutTouchingUrgent() {
        val ev = botEvent(urgency = "normal", body = "Ordinary after dismissing urgent bubble")
        val normalId = ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.NORMAL)
        val urgentId = ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.URGENT)
        val emergencyId = ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.EMERGENCY)

        val hostId = BubblePolicy.detectActiveBubbleHost(
            activeNotifications = listOf(
                BubblePolicy.ActiveBotNotification(id = urgentId, hasBubbleFlag = false, isDismissed = false),
            ),
            normalId = normalId,
            urgentId = urgentId,
            emergencyId = emergencyId,
        )
        assertNull("notification without FLAG_BUBBLE must NOT be treated as active bubble host", hostId)

        val hostIdDismissed = BubblePolicy.detectActiveBubbleHost(
            activeNotifications = listOf(
                BubblePolicy.ActiveBotNotification(id = urgentId, hasBubbleFlag = true, isDismissed = true),
            ),
            normalId = normalId,
            urgentId = urgentId,
            emergencyId = emergencyId,
        )
        assertNull("dismissed bubble host must NOT block future bubbles", hostIdDismissed)

        val plan = BubblePolicy.planBotNotification(
            event = ev,
            isVisibleInMain = false,
            isVisibleInBubble = false,
            activeNormal = false,
            activeUrgent = true,
            activeUrgentUnread = true,
            activeEmergency = false,
            activeEmergencyUnread = false,
            activeBubbleHostId = hostId,
        )
        assertFalse(plan.suppress)
        assertEquals(normalId, plan.postNotificationId)
        assertTrue("ordinary message must bubble again after urgent bubble was dismissed", plan.attachBubble)
        assertNull("must NOT cancel or hide unread urgent notification in shade", plan.cancelBeforePostingId)
    }

    // --- Burst arrival race: back-to-back urgent & ordinary before Android sets FLAG_BUBBLE ---

    @Test
    fun burstUrgentThenOrdinaryBeforeFlagBubbleProducesSingleBubble() {
        val urgentEv = botEvent(id = 100L, urgency = "urgent", body = "Burst urgent")
        val ordinaryEv = botEvent(id = 101L, urgency = "normal", body = "Burst ordinary")
        val normalId = ConversationNotifier.notificationIdFor(urgentEv.conversationId, AlertLevel.NORMAL)
        val urgentId = ConversationNotifier.notificationIdFor(urgentEv.conversationId, AlertLevel.URGENT)
        val emergencyId = ConversationNotifier.notificationIdFor(urgentEv.conversationId, AlertLevel.EMERGENCY)

        val pending = BubblePolicy.PendingBubbleHost(
            notificationId = urgentId,
            postedAtMs = 10_000L,
            isUrgent = true,
        )
        val bubblesAllowed = BubblePolicy.canConversationBubble(
            sdkInt = 36,
            bubblesEnabledSystem = true,
            bubblePreference = NotificationManager.BUBBLE_PREFERENCE_ALL,
            conversationChannelCanBubble = null,
        )
        assertTrue(bubblesAllowed)

        val hostPendingFlag = BubblePolicy.detectActiveBubbleHost(
            activeNotifications = listOf(
                BubblePolicy.ActiveBotNotification(id = urgentId, hasBubbleFlag = false, isDismissed = false),
            ),
            normalId = normalId,
            urgentId = urgentId,
            emergencyId = emergencyId,
            pendingBubbleHost = pending,
            bubblesAllowed = bubblesAllowed,
            nowMs = 10_050L,
        )
        assertEquals(urgentId, hostPendingFlag)

        val hostInFlight = BubblePolicy.detectActiveBubbleHost(
            activeNotifications = emptyList(),
            normalId = normalId,
            urgentId = urgentId,
            emergencyId = emergencyId,
            pendingBubbleHost = pending,
            bubblesAllowed = bubblesAllowed,
            nowMs = 10_050L,
        )
        assertEquals(urgentId, hostInFlight)

        val plan = BubblePolicy.planBotNotification(
            event = ordinaryEv,
            isVisibleInMain = false,
            isVisibleInBubble = false,
            activeNormal = false,
            activeUrgent = true,
            activeUrgentUnread = true,
            activeEmergency = false,
            activeEmergencyUnread = false,
            activeBubbleHostId = hostPendingFlag,
        )
        assertFalse(plan.suppress)
        assertEquals(normalId, plan.postNotificationId)
        assertFalse("ordinary must NOT attach a second bubble during urgent->ordinary burst", plan.attachBubble)
        assertNull("ordinary must NEVER cancel unread urgent", plan.cancelBeforePostingId)
    }

    @Test
    fun burstOrdinaryThenUrgentBeforeFlagBubbleProducesSingleBubble() {
        val ordinaryEv = botEvent(id = 110L, urgency = "normal", body = "Burst ordinary")
        val urgentEv = botEvent(id = 111L, urgency = "urgent", body = "Burst urgent")
        val normalId = ConversationNotifier.notificationIdFor(ordinaryEv.conversationId, AlertLevel.NORMAL)
        val urgentId = ConversationNotifier.notificationIdFor(ordinaryEv.conversationId, AlertLevel.URGENT)
        val emergencyId = ConversationNotifier.notificationIdFor(ordinaryEv.conversationId, AlertLevel.EMERGENCY)

        val pending = BubblePolicy.PendingBubbleHost(
            notificationId = normalId,
            postedAtMs = 20_000L,
            isUrgent = false,
        )

        val hostPendingFlag = BubblePolicy.detectActiveBubbleHost(
            activeNotifications = listOf(
                BubblePolicy.ActiveBotNotification(id = normalId, hasBubbleFlag = false, isDismissed = false),
            ),
            normalId = normalId,
            urgentId = urgentId,
            emergencyId = emergencyId,
            pendingBubbleHost = pending,
            bubblesAllowed = true,
            nowMs = 20_020L,
        )
        assertEquals(normalId, hostPendingFlag)

        val hostInFlight = BubblePolicy.detectActiveBubbleHost(
            activeNotifications = emptyList(),
            normalId = normalId,
            urgentId = urgentId,
            emergencyId = emergencyId,
            pendingBubbleHost = pending,
            bubblesAllowed = true,
            nowMs = 20_020L,
        )
        assertEquals(normalId, hostInFlight)

        val plan = BubblePolicy.planBotNotification(
            event = urgentEv,
            isVisibleInMain = false,
            isVisibleInBubble = false,
            activeNormal = true,
            activeUrgent = false,
            activeUrgentUnread = false,
            activeEmergency = false,
            activeEmergencyUnread = false,
            activeBubbleHostId = hostPendingFlag,
        )
        assertFalse(plan.suppress)
        assertEquals(urgentId, plan.postNotificationId)
        assertTrue("urgent must take over the bot's single bubble", plan.attachBubble)
        assertNull("must keep unread ordinary notice in shade", plan.cancelBeforePostingId)
        assertEquals("urgent must demote the just-posted ordinary bubble host so only 1 bubble exists", normalId, plan.demoteToShadeWithoutBubbleId)
    }

    @Test
    fun dismissedPendingBubbleHostIsNotTreatedAsActive() {
        val ev = botEvent(id = 120L, urgency = "normal", body = "After quick dismiss")
        val normalId = ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.NORMAL)
        val urgentId = ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.URGENT)
        val emergencyId = ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.EMERGENCY)

        val pending = BubblePolicy.PendingBubbleHost(
            notificationId = urgentId,
            postedAtMs = 30_000L,
            isUrgent = true,
        )

        val hostId = BubblePolicy.detectActiveBubbleHost(
            activeNotifications = listOf(
                BubblePolicy.ActiveBotNotification(id = urgentId, hasBubbleFlag = false, isDismissed = true),
            ),
            normalId = normalId,
            urgentId = urgentId,
            emergencyId = emergencyId,
            pendingBubbleHost = pending,
            bubblesAllowed = true,
            nowMs = 30_500L,
        )
        assertNull("dismissed notice must NEVER act as bubble host even within pending window", hostId)

        val expiredHostId = BubblePolicy.detectActiveBubbleHost(
            activeNotifications = listOf(
                BubblePolicy.ActiveBotNotification(id = urgentId, hasBubbleFlag = false, isDismissed = false),
            ),
            normalId = normalId,
            urgentId = urgentId,
            emergencyId = emergencyId,
            pendingBubbleHost = pending,
            bubblesAllowed = true,
            nowMs = 30_000L + BubblePolicy.PENDING_BUBBLE_FLAG_WINDOW_MS + 1L,
        )
        assertNull("expired pending host without FLAG_BUBBLE must NOT block future bubbles", expiredHostId)
    }

    // --- With bubbles off, urgent notice never cancels unread ordinary notice ---

    @Test
    fun withBubblesOffUrgentNoticeKeepsUnreadOrdinaryNoticeIntact() {
        val ev = botEvent(urgency = "urgent", body = "Urgent alert while bubbles are off")
        val normalId = ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.NORMAL)
        val urgentId = ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.URGENT)
        val emergencyId = ConversationNotifier.notificationIdFor(ev.conversationId, AlertLevel.EMERGENCY)

        assertTrue(
            BubblePolicy.canConversationBubble(
                sdkInt = 36,
                bubblesEnabledSystem = true,
                bubblePreference = NotificationManager.BUBBLE_PREFERENCE_ALL,
                conversationChannelCanBubble = false,
            ),
        )
        assertFalse(
            BubblePolicy.canConversationBubble(
                sdkInt = 36,
                bubblesEnabledSystem = false,
                bubblePreference = NotificationManager.BUBBLE_PREFERENCE_ALL,
                conversationChannelCanBubble = null,
            ),
        )
        assertFalse(
            BubblePolicy.canConversationBubble(
                sdkInt = 36,
                bubblesEnabledSystem = true,
                bubblePreference = NotificationManager.BUBBLE_PREFERENCE_NONE,
                conversationChannelCanBubble = null,
            ),
        )
        assertFalse(
            BubblePolicy.canConversationBubble(
                sdkInt = 36,
                bubblesEnabledSystem = true,
                bubblePreference = NotificationManager.BUBBLE_PREFERENCE_SELECTED,
                conversationChannelCanBubble = null,
            ),
        )
        assertTrue(
            BubblePolicy.canConversationBubble(
                sdkInt = 36,
                bubblesEnabledSystem = true,
                bubblePreference = NotificationManager.BUBBLE_PREFERENCE_SELECTED,
                conversationChannelCanBubble = true,
            ),
        )

        val hostId = BubblePolicy.detectActiveBubbleHost(
            activeNotifications = listOf(
                BubblePolicy.ActiveBotNotification(id = normalId, hasBubbleFlag = false, isDismissed = false),
            ),
            normalId = normalId,
            urgentId = urgentId,
            emergencyId = emergencyId,
            pendingBubbleHost = BubblePolicy.PendingBubbleHost(
                notificationId = normalId,
                postedAtMs = 40_000L,
                isUrgent = false,
            ),
            bubblesAllowed = false,
            nowMs = 40_010L,
        )
        assertNull(hostId)

        val plan = BubblePolicy.planBotNotification(
            event = ev,
            isVisibleInMain = false,
            isVisibleInBubble = false,
            activeNormal = true,
            activeUrgent = false,
            activeUrgentUnread = false,
            activeEmergency = false,
            activeEmergencyUnread = false,
            activeBubbleHostId = hostId,
        )
        assertFalse(plan.suppress)
        assertEquals(urgentId, plan.postNotificationId)
        assertEquals(ConversationNotifier.CHANNEL_URGENT_ALARM, plan.channelId)
        assertNull("must NEVER cancel ordinary notification when nothing is actually bubbling", plan.cancelBeforePostingId)
    }

    // --- Integration with AlertCoordinator: silent restore on update, bubble visible, emergency bypass ---

    @Test
    fun coordinatorUnreadReplayAndBootRestoreNeverRingAndPreserveBotAvatar() {
        val kv = object : KeyValueStore {
            private val map = mutableMapOf<String, String>()
            override fun getString(key: String): String? = map[key]
            override fun putString(key: String, value: String) { map[key] = value }
        }
        val store = PendingNoticeStore(kv)
        val alarms = mutableListOf<Int>()
        val silentUrgents = mutableListOf<NotificationEvent>()
        val silentNormals = mutableListOf<Pair<NotificationEvent, Boolean>>()
        val keptOpenBubbleCancels = mutableListOf<Int>()
        val sink = object : NotificationSink {
            override fun postNormal(notificationId: Int, channelId: String, event: NotificationEvent, silent: Boolean) {
                silentNormals.add(event to silent)
            }
            override fun postSilentUrgent(notificationId: Int, channelId: String, event: NotificationEvent, sentTimeLabel: String) {
                silentUrgents.add(event)
            }
            override fun postAlarm(notificationId: Int, channelId: String, event: NotificationEvent, sentTimeLabel: String) {
                alarms.add(notificationId)
            }
            override fun postSummaryAlarm(notificationId: Int, channelId: String, title: String, lines: List<String>, targetUrl: String) {
                alarms.add(notificationId)
            }
            override fun silenceAlarm(notificationId: Int) {}
            override fun cancel(notificationId: Int) {}
            override fun cancelKeepingOpenBubble(notificationId: Int) {
                keptOpenBubbleCancels.add(notificationId)
            }
            override fun dismissed(notificationId: Int) {}
        }
        val scheduler = object : AlarmScheduler {
            override fun scheduleMorningWake(triggerAt: Instant) {}
            override fun cancelMorningWake() {}
            override fun scheduleSilenceTimeout(notificationId: Int, triggerAt: Instant) {}
            override fun cancelSilenceTimeout(notificationId: Int) {}
            override fun scheduleLateBatchFlush(delayMs: Long) {}
        }
        val daytime = Instant.parse("2026-12-23T15:00:00Z")
        val coord = AlertCoordinator(
            store = store,
            sink = sink,
            scheduler = scheduler,
            nowProvider = { daytime },
            zoneProvider = { ZoneId.of("UTC") },
            quietHoursProvider = { (23 * 60) to (8 * 60) },
            quietFor = QuietFor(kv, { 0L }, { 1 }),
            isConversationVisible = { _, _ -> true }, // simulate bot bubble open on screen
        )

        // 1. Re-shown notices after update via unread_replay MUST be silent and keep botEmoji/avatarTone.
        val replayUrgent = botEvent(id = 301L, urgency = "urgent", emoji = "🧭").copy(avatarTone = 3)
        val replayNormal = botEvent(id = 302L, urgency = "normal", emoji = "🧭").copy(avatarTone = 3)
        coord.onUnreadReplayEvent(replayUrgent)
        coord.onUnreadReplayEvent(replayNormal)
        assertTrue("re-shown notices after update must NEVER ring", alarms.isEmpty())
        assertEquals(1, silentUrgents.size)
        assertEquals("🧭", silentUrgents.single().botEmoji)
        assertEquals(3, silentUrgents.single().avatarTone)
        assertEquals(1, silentNormals.size)
        assertTrue("replayed normal notice must be silent", silentNormals.single().second)

        // 2. Boot/update restore also posts silently without ringing and keeps botEmoji/avatarTone.
        silentUrgents.clear()
        silentNormals.clear()
        coord.onBootOrAppUpdate()
        assertTrue("boot/update restore must NEVER ring", alarms.isEmpty())
        assertEquals("🧭", silentUrgents.single().botEmoji)
        assertEquals(3, silentUrgents.single().avatarTone)

        // 3. Emergency notice arrives while bot's bubble is open -> MUST ring on CHANNEL_EMERGENCY_ALARM!
        val emergency = botEvent(id = 303L, urgency = "urgent", alertLevel = "emergency", body = "Disk full!")
        coord.onNotificationEvent(emergency)
        assertEquals(
            listOf(ConversationNotifier.notificationIdFor(emergency.conversationId, AlertLevel.EMERGENCY)),
            alarms,
        )

        // 4. A person opening the bubble calls onBubbleVisible -> clears pending notices via cancelKeepingOpenBubble.
        coord.onBubbleVisible(emergency.conversationId, openedAt = Long.MAX_VALUE)
        assertTrue(store.allPending().isEmpty())
        assertTrue(keptOpenBubbleCancels.contains(ConversationNotifier.notificationIdFor(emergency.conversationId, AlertLevel.EMERGENCY)))
    }

    @Test
    fun readNoticeLinesNeverReturnInLaterNoticesWhileUnreadSiblingAndMorningRepostStay() {
        val kv = object : KeyValueStore {
            private val map = mutableMapOf<String, String>()
            override fun getString(key: String): String? = map[key]
            override fun putString(key: String, value: String) { map[key] = value }
        }
        val store = PendingNoticeStore(kv)
        val history = BubblePolicy.BubbleMessageHistory()
        var clock = Instant.parse("2026-12-24T15:00:00Z")
        val repostCancels = mutableListOf<Int>()
        val silentNormals = mutableListOf<Pair<NotificationEvent, Boolean>>()

        val sink = object : NotificationSink {
            override fun postNormal(notificationId: Int, channelId: String, event: NotificationEvent, silent: Boolean) {
                silentNormals.add(event to silent)
                history.append(
                    notificationId,
                    BubblePolicy.BubbleMessageEntry(
                        text = event.body,
                        timestampMs = clock.toEpochMilli(),
                        senderName = event.conversationTitle,
                        level = AlertLevel.NORMAL,
                        notificationId = notificationId,
                        eventId = event.id,
                    ),
                )
            }
            override fun postSilentUrgent(notificationId: Int, channelId: String, event: NotificationEvent, sentTimeLabel: String) {
                val text = if (sentTimeLabel.isBlank()) event.body else "Sent $sentTimeLabel — ${event.body}"
                history.append(
                    notificationId,
                    BubblePolicy.BubbleMessageEntry(
                        text = text,
                        timestampMs = clock.toEpochMilli(),
                        senderName = event.conversationTitle,
                        level = QuietWindow.classify(event),
                        notificationId = notificationId,
                        eventId = event.id,
                    ),
                )
            }
            override fun postAlarm(notificationId: Int, channelId: String, event: NotificationEvent, sentTimeLabel: String) {
                val text = if (sentTimeLabel.isBlank()) event.body else "Sent $sentTimeLabel — ${event.body}"
                history.append(
                    notificationId,
                    BubblePolicy.BubbleMessageEntry(
                        text = text,
                        timestampMs = clock.toEpochMilli(),
                        senderName = event.conversationTitle,
                        level = QuietWindow.classify(event),
                        notificationId = notificationId,
                        eventId = event.id,
                    ),
                )
            }
            override fun postSummaryAlarm(notificationId: Int, channelId: String, title: String, lines: List<String>, targetUrl: String) {}
            override fun silenceAlarm(notificationId: Int) {}
            override fun cancel(notificationId: Int) {
                history.removeByNotificationId(notificationId)
            }
            override fun cancelKeepingOpenBubble(notificationId: Int) {
                history.removeByNotificationId(notificationId)
            }
            override fun cancelForRepost(notificationId: Int) {
                // Not a read: keep history intact for 8 AM promotion.
                repostCancels.add(notificationId)
            }
            override fun forgetReadEvents(eventIds: Set<Long>) {
                history.removeByEventIds(eventIds)
            }
            override fun dismissed(notificationId: Int) {
                history.removeByNotificationId(notificationId)
            }
        }
        val scheduler = object : AlarmScheduler {
            override fun scheduleMorningWake(triggerAt: Instant) {}
            override fun cancelMorningWake() {}
            override fun scheduleSilenceTimeout(notificationId: Int, triggerAt: Instant) {}
            override fun cancelSilenceTimeout(notificationId: Int) {}
            override fun scheduleLateBatchFlush(delayMs: Long) {}
        }
        val coord = AlertCoordinator(
            store = store,
            sink = sink,
            scheduler = scheduler,
            nowProvider = { clock },
            zoneProvider = { ZoneId.of("UTC") },
            quietHoursProvider = { (23 * 60) to (8 * 60) },
            quietFor = QuietFor(kv, { 0L }, { 1 }),
            isConversationVisible = { _, _ -> false },
        )

        val conv = "bot-00000000-0000-0000-0000-000000000001"
        val normalId = ConversationNotifier.notificationIdFor(conv, AlertLevel.NORMAL)
        val urgentId = ConversationNotifier.notificationIdFor(conv, AlertLevel.URGENT)

        // 1. Read in an open bubble, then a new ordinary notice arrives -> shows ONLY the new line.
        coord.onNotificationEvent(botEvent(id = 401L, urgency = "urgent", body = "Old urgent read in bubble", createdAtMs = clock.toEpochMilli()))
        coord.onNotificationEvent(botEvent(id = 402L, urgency = "normal", body = "Old ordinary read in bubble", createdAtMs = clock.toEpochMilli()))
        coord.onBubbleVisible(conv)
        assertTrue("urgent lines cleared on open-bubble read", history.snapshot(urgentId).isEmpty())
        assertTrue("ordinary lines cleared on open-bubble read", history.snapshot(normalId).isEmpty())

        coord.onNotificationEvent(botEvent(id = 403L, urgency = "normal", body = "Brand new ordinary line", createdAtMs = clock.toEpochMilli()))
        assertEquals(listOf("Brand new ordinary line"), history.snapshot(normalId).map { it.text })
        assertTrue(history.snapshot(urgentId).isEmpty())

        // 2. Sibling unread notice keeps its line when only one notice (or one eventId) is read/swiped.
        coord.onNotificationEvent(botEvent(id = 404L, urgency = "urgent", body = "Still unread urgent", createdAtMs = clock.toEpochMilli()))
        coord.onNotificationEvent(botEvent(id = 405L, urgency = "normal", body = "Read ordinary event", createdAtMs = clock.toEpochMilli()))
        // Server marks ONLY event 405 read via conversation_read(eventIds=[405]):
        coord.onConversationReadElsewhere(conv, setOf(405L))
        assertEquals(listOf("Brand new ordinary line"), history.snapshot(normalId).map { it.text })
        assertEquals(listOf("Still unread urgent"), history.snapshot(urgentId).map { it.text })
        // Swiping normalId away removes normalId's lines while keeping unread urgentId intact:
        coord.onNotificationSwiped(conv, normalId, setOf(403L))
        assertTrue(history.snapshot(normalId).isEmpty())
        assertEquals(listOf("Still unread urgent"), history.snapshot(urgentId).map { it.text })

        // Reading urgentId on another device clears urgentId completely:
        coord.onConversationReadElsewhere(conv, setOf(404L))
        assertTrue(history.snapshot(urgentId).isEmpty())

        // 3. 8 AM repost keeps the overnight notice's text (cancelForRepost does NOT wipe history).
        clock = Instant.parse("2026-12-25T02:15:00Z")
        coord.onNotificationEvent(botEvent(id = 410L, urgency = "urgent", body = "Overnight alert", createdAtMs = clock.toEpochMilli()))
        assertEquals(listOf("Sent 02:15 — Overnight alert"), history.snapshot(urgentId).map { it.text })

        clock = Instant.parse("2026-12-25T08:00:00Z")
        coord.onMorningAlarmFired()
        assertEquals(listOf(urgentId), repostCancels)
        assertEquals(
            "8 AM promotion must keep overnight line without wiping or duplicating it",
            listOf("Sent 02:15 — Overnight alert"),
            history.snapshot(urgentId).map { it.text },
        )
    }

    @Test
    fun manifestConfiguresBubbleActivityWithoutAddingPermissionsBeyondV4() {
        val manifest = javax.xml.parsers.DocumentBuilderFactory.newInstance().newDocumentBuilder()
            .parse(java.io.File("src/main/AndroidManifest.xml"))

        val activities = manifest.getElementsByTagName("activity")
        val bubble = (0 until activities.length)
            .map { activities.item(it) as org.w3c.dom.Element }
            .single { it.getAttribute("android:name") == ".BubbleActivity" }
        assertEquals("true", bubble.getAttribute("android:allowEmbedded"))
        assertEquals("true", bubble.getAttribute("android:resizeableActivity"))
        assertEquals("always", bubble.getAttribute("android:documentLaunchMode"))
        assertEquals("false", bubble.getAttribute("android:exported"))

        val perms = manifest.getElementsByTagName("uses-permission")
        val permNames = (0 until perms.length)
            .map { (perms.item(it) as org.w3c.dom.Element).getAttribute("android:name") }
            .toSet()
        assertEquals(
            setOf(
                "android.permission.INTERNET",
                "android.permission.POST_NOTIFICATIONS",
                "android.permission.RECORD_AUDIO",
                "android.permission.MODIFY_AUDIO_SETTINGS",
                "android.permission.FOREGROUND_SERVICE",
                "android.permission.FOREGROUND_SERVICE_REMOTE_MESSAGING",
                "android.permission.RECEIVE_BOOT_COMPLETED",
                "android.permission.USE_EXACT_ALARM",
                "android.permission.VIBRATE",
                "android.permission.SCHEDULE_EXACT_ALARM",
            ),
            permNames,
        )
    }
}
