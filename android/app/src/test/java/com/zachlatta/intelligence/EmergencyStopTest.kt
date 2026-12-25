package com.zachlatta.intelligence

import android.Manifest
import android.app.Activity
import android.app.Application
import android.app.NotificationManager
import android.content.Intent
import android.os.Bundle
import android.os.Looper
import android.os.SystemClock
import android.os.Vibrator
import android.view.MotionEvent
import android.view.View
import android.webkit.RenderProcessGoneDetail
import android.webkit.WebView
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.android.controller.ActivityController
import org.robolectric.annotation.Config
import java.time.Duration

/**
 * A sounding emergency stops by a touch and by nothing else: every way there is, through the app's own
 * windows ([MainActivity], [BubbleActivity]) and receivers. It sounds while the phone vibrates.
 */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
class EmergencyStopTest {
    private val app: Application get() = RuntimeEnvironment.getApplication()
    private val server = "https://example.com"
    private val alpha = "bot-id-of-alpha"
    private val beta = "bot-id-of-beta"
    private var nextId = 100L

    @Before
    fun setUp() {
        shadowOf(app).grantPermissions(Manifest.permission.POST_NOTIFICATIONS, Manifest.permission.RECORD_AUDIO)
        AppPrefs(app).serverUrl = server
        forgetProcess()
    }

    @After
    fun tearDown() = forgetProcess()

    /** The app's singletons outlive a test; each test is a process of its own. */
    private fun forgetProcess() {
        for (bot in listOf(alpha, beta)) AlarmRinger.stop(emergencyId(bot))
        ActiveConversationTracker.resetForTest()
        AlertRuntime::class.java.getDeclaredField("instance").apply { isAccessible = true }.set(null, null)
    }

    // What the phone does.

    private fun emergencyId(bot: String) = ConversationNotifier.notificationIdFor(bot, AlertLevel.EMERGENCY)

    private fun emergencyFrom(bot: String) = AlertRuntime.coordinator(app).onNotificationEvent(event(bot))

    private fun event(bot: String) = NotificationEvent(
        id = nextId++, kind = "bot_alert", conversationId = bot, conversationTitle = "Example Bot",
        title = "Example Bot", body = "Example emergency", url = urlOf(bot), tag = bot,
        urgency = "urgent", alertLevel = "emergency", createdAtMs = System.currentTimeMillis(),
    )

    private fun urlOf(bot: String) = "/bots/" + bot.removePrefix("bot-id-of-")

    private val sounds: Boolean get() = shadowOf(app.getSystemService(Vibrator::class.java)).isVibrating

    private fun notice(bot: String) = shadowOf(app.getSystemService(NotificationManager::class.java)).getNotification(emergencyId(bot))

    private fun assertSoundsOn(what: String) {
        assertTrue("$what: the alarm goes on", sounds)
        assertTrue("$what: the notice stays", notice(alpha) != null)
    }

    private fun assertStopped(what: String) = assertFalse("$what: the alarm stops", sounds)

    private fun passes(ms: Long) = shadowOf(Looper.getMainLooper()).idleFor(Duration.ofMillis(ms))

    private fun screenOff() = shadowOf(power).turnScreenOn(false).also { passes(1) }

    private fun screenOn(locked: Boolean) {
        shadowOf(keyguard).setKeyguardLocked(locked)
        shadowOf(power).turnScreenOn(true)
        passes(1)
    }

    private fun unlocked() {
        shadowOf(keyguard).setKeyguardLocked(false)
        app.sendBroadcast(Intent(Intent.ACTION_USER_PRESENT))
        passes(1)
    }

    private val power get() = app.getSystemService(android.os.PowerManager::class.java)
    private val keyguard get() = app.getSystemService(android.app.KeyguardManager::class.java)

    private val Activity.web: WebView
        get() = findViewById(if (this is MainActivity) R.id.main_webview else R.id.bubble_webview)

    /** The page goes to [path], by itself: a load that ends, a redirect, a reload. */
    private fun Activity.pageGoesTo(path: String, reload: Boolean = false) {
        val client = shadowOf(web).webViewClient
        client.doUpdateVisitedHistory(web, server + path, reload)
        client.onPageFinished(web, server + path)
    }

    private fun Activity.rendererDies() {
        val gone = object : RenderProcessGoneDetail() {
            override fun didCrash() = true
            override fun rendererPriorityAtExit() = 0
        }
        assertTrue(shadowOf(web).webViewClient.onRenderProcessGone(web, gone))
        passes(1)
    }

    /** A finger on [on], through the window as Android sends it, and [draggedPx] along it. */
    private fun Activity.touch(on: View = web, draggedPx: Float = 0f) {
        // A WebView is laid out by the browser engine, which Robolectric has not: it fills its frame.
        (web.parent as View).let {
            web.right = it.width
            web.bottom = it.height
        }
        val t = SystemClock.uptimeMillis()
        val at = IntArray(2).also(on::getLocationInWindow)
        val x = at[0] + on.width / 2f
        val y = at[1] + on.height / 2f
        assertTrue("${on.id} is on screen", on.width > 0 && on.height > 0)
        for ((action, dy) in listOf(MotionEvent.ACTION_DOWN to 0f, MotionEvent.ACTION_MOVE to draggedPx, MotionEvent.ACTION_UP to draggedPx)) {
            val event = MotionEvent.obtain(t, SystemClock.uptimeMillis(), action, x, y - dy, 0)
            dispatchTouchEvent(event)
            event.recycle()
        }
    }

    /** What [PageSelections.SCRIPT] tells of a person's click that goes from one page to another. */
    private fun Activity.clicks(from: String, to: String, sourceOrigin: String = server) {
        val configurator = javaClass.getDeclaredField("configurator").apply { isAccessible = true }.get(this) as WebViewConfigurator
        configurator.receiveSelection("""{"from":"$server$from","to":"$server$to","ageMs":0}""", sourceOrigin, isMainFrame = true)
    }

    /** Android marks the notice of a bubble that is opened, and nothing else does. */
    private fun bubbleTapped(bot: String) {
        val bubble = requireNotNull(notice(bot)?.bubbleMetadata)
        bubble.javaClass.getMethod("setSuppressNotification", Boolean::class.javaPrimitiveType).invoke(bubble, true)
    }

    private fun Activity.goBackInPage(from: String, to: String) {
        // Robolectric's page history: where it was, and where it is.
        shadowOf(web).pushEntryToHistory(server + to)
        shadowOf(web).pushEntryToHistory(server + from)
        (this as androidx.activity.ComponentActivity).onBackPressedDispatcher.onBackPressed()
        pageGoesTo(to)
    }

    private fun <A : Activity> ActivityController<A>.toFront() = apply { restart().start().resume().topActivityResumed(true) }
    private fun <A : Activity> ActivityController<A>.toBack() = apply { topActivityResumed(false).pause().stop() }

    /** The app, or the bubble of [bot], in front with its chat, for a while already. */
    private fun mainOn(path: String): ActivityController<MainActivity> =
        Robolectric.buildActivity(MainActivity::class.java).setup().topActivityResumed(true).also {
            it.get().pageGoesTo(path)
            passes(10_000)
        }

    private fun bubbleOf(bot: String): ActivityController<BubbleActivity> =
        Robolectric.buildActivity(BubbleActivity::class.java, bubbleIntent(bot)).setup().topActivityResumed(true).also {
            it.get().pageGoesTo(urlOf(bot))
            passes(10_000)
        }

    private fun bubbleIntent(bot: String) = Intent(app, BubbleActivity::class.java)
        .putExtra(BubbleActivity.EXTRA_TARGET_URL, server + urlOf(bot))
        .putExtra(BubbleActivity.EXTRA_CONVERSATION_ID, bot)

    /** Does [act] with alpha's emergency sounding over its open chat, in the app and in its bubble. */
    private fun inBothWindows(act: (ActivityController<out Activity>, String) -> Unit) {
        for (open in listOf<() -> ActivityController<out Activity>>({ mainOn("/bots/alpha") }, { bubbleOf(alpha) })) {
            val window = open()
            emergencyFrom(alpha)
            val name = window.get().javaClass.simpleName
            assertSoundsOn("$name at the start")
            act(window, name)
            nextPhone(window)
        }
    }

    private fun nextPhone(window: ActivityController<out Activity>) {
        window.pause().stop().destroy()
        app.getSystemService(NotificationManager::class.java).cancelAll()
        forgetProcess()
    }

    // Never by anything but a touch.

    @Test
    fun aPageLoadARedirectAndAReloadDoNotStopIt() = inBothWindows { w, name ->
        w.get().pageGoesTo("/bots/alpha")
        assertSoundsOn("$name, page load")
        w.get().pageGoesTo("/bots/alpha", reload = true)
        assertSoundsOn("$name, reload")
        w.get().pageGoesTo("/login")
        w.get().pageGoesTo("/bots/alpha")
        assertSoundsOn("$name, redirect")
    }

    @Test
    fun aReloadRightAfterATouchInTheOpenChatDoesNotStopIt() = inBothWindows { w, name ->
        w.get().touch()
        w.get().pageGoesTo("/bots/alpha", reload = true)
        assertSoundsOn(name)
    }

    @Test
    fun aRendererCrashDoesNotStopIt() = inBothWindows { w, name ->
        w.get().rendererDies()
        w.get().pageGoesTo("/bots/alpha")
        assertSoundsOn(name)
    }

    @Test
    fun aRotationDoesNotStopIt() = inBothWindows { w, name ->
        val turned = android.content.res.Configuration(w.get().resources.configuration).apply {
            orientation = android.content.res.Configuration.ORIENTATION_LANDSCAPE
        }
        w.get().onConfigurationChanged(turned)
        w.get().pageGoesTo("/bots/alpha")
        assertSoundsOn(name)
    }

    @Test
    fun aWindowBuiltAnewForANewThemeOrTextSizeDoesNotStopIt() = inBothWindows { w, name ->
        w.recreate()
        w.get().pageGoesTo("/bots/alpha")
        assertSoundsOn(name)
    }

    /** Android dropped the window and builds it from its state, with the notice it was once started by. */
    @Test
    fun aWindowBuiltAnewWithAnOldNoticesIntentDoesNotStopIt() {
        val old = Intent().setClassName(app, MainActivity.NOTICE_OPEN)
            .putExtra(MainActivity.EXTRA_TARGET_URL, "$server/bots/alpha")
            .putExtra(MainActivity.EXTRA_NOTIFICATION_ID, emergencyId(alpha))
            .putExtra(MainActivity.EXTRA_CONVERSATION_ID, alpha)
            .putExtra(MainActivity.EXTRA_EVENT_IDS, longArrayOf(1))
        emergencyFrom(alpha)
        val w = Robolectric.buildActivity(MainActivity::class.java, old).setup(Bundle())
        w.get().pageGoesTo("/bots/alpha")
        assertSoundsOn("built anew")
    }

    @Test
    fun theScreenTurningOnDoesNotStopItWithoutALockScreen() = inBothWindows { w, name ->
        screenOff()
        w.toBack()
        passes(5_000)
        w.toFront() // Android shows the window first and says that the screen is on after that
        assertSoundsOn("$name, before Android says so")
        screenOn(locked = false)
        w.get().pageGoesTo("/bots/alpha")
        assertSoundsOn("$name, after")
    }

    @Test
    fun theScreenTurningOnDoesNotStopItWhenAndroidSaysSoFirst() = inBothWindows { w, name ->
        screenOff()
        w.toBack()
        passes(5_000)
        screenOn(locked = false)
        w.toFront()
        assertSoundsOn(name)
    }

    @Test
    fun afterTheUnlockItSoundsUntilTheFirstTouchInItsChat() = inBothWindows { w, name ->
        screenOff()
        w.toBack()
        passes(3_000)
        screenOn(locked = true)
        passes(3_000)
        w.toFront()
        unlocked()
        w.get().pageGoesTo("/bots/alpha")
        assertSoundsOn("$name, unlocked")
        w.get().touch()
        assertStopped("$name, touched")
    }

    @Test
    fun anAndroidDialogThatClosesByItselfDoesNotStopIt() = inBothWindows { w, name ->
        w.userLeaving()
        w.topActivityResumed(false).pause()
        w.resume().topActivityResumed(true)
        assertSoundsOn(name)
    }

    @Test
    fun aReconnectAndBeingReadDoNotStopIt() = inBothWindows { _, name ->
        val c = AlertRuntime.coordinator(app)
        val same = event(alpha).copy(id = nextId - 2) // the one that sounds, sent again
        c.onConversationReadElsewhere(alpha, setOf(same.id))
        c.onNotificationEvent(same)
        c.onUnreadReplayEvent(same)
        c.onTimezoneOrSettingsChanged()
        assertSoundsOn(name)
    }

    @Test
    fun anotherBotsChatDoesNotStopIt() {
        // Alpha's chat was open; its emergency comes while the app is behind another one.
        val main = mainOn("/bots/alpha")
        main.userLeaving().toBack()
        emergencyFrom(alpha)
        emergencyFrom(beta)
        // Beta's notice brings the app to the front, where alpha's chat still is until beta's has loaded.
        val c = AlertRuntime.coordinator(app)
        main.newIntent(
            shadowOf(notice(beta).contentIntent).savedIntent,
        ).toFront()
        assertSoundsOn("beta's notice opened")
        assertEquals("beta's own is gone", null, notice(beta))
        main.get().pageGoesTo("/bots/beta")
        assertSoundsOn("beta's chat loaded")

        emergencyFrom(beta)
        bubbleOf(beta)
        assertSoundsOn("beta's bubble opened")
        c.onNotificationSwiped(beta, emergencyId(beta), emptySet())
        assertSoundsOn("beta's notice swiped away")
    }

    // Always by a touch.

    @Test
    fun openingItsNoticeStopsIt() {
        for (running in listOf(false, true)) {
            val main = if (running) mainOn("/bots/alpha") else null
            emergencyFrom(alpha)
            assertSoundsOn("before")
            val tap = shadowOf(notice(alpha).contentIntent).savedIntent
            if (main != null) {
                main.pause().newIntent(tap).resume()
            } else {
                Robolectric.buildActivity(MainActivity::class.java, tap).setup()
            }
            assertStopped("running=$running")
        }
    }

    @Test
    fun swipingItsNoticeAwayStopsIt() {
        mainOn("/bots/alpha")
        emergencyFrom(alpha)
        assertSoundsOn("before")
        UrgentAlarmReceiver().onReceive(app, shadowOf(notice(alpha).deleteIntent).savedIntent)
        assertStopped("swiped")
    }

    @Test
    fun openingItsBubbleStopsIt() {
        emergencyFrom(alpha)
        assertSoundsOn("before")
        val bubble = Robolectric.buildActivity(BubbleActivity::class.java, bubbleIntent(alpha)).setup().topActivityResumed(true)
        assertStopped("a new bubble")

        bubble.get().pageGoesTo("/bots/alpha")
        bubble.toBack()
        emergencyFrom(alpha)
        assertSoundsOn("closed")
        bubble.toFront()
        bubbleTapped(alpha) // Android says so a moment after it shows the window
        passes(250)
        assertStopped("opened again")
    }

    /** A call covers the open bubble and ends by itself, for Android the same as closing and opening it. */
    @Test
    fun aBubbleThatWasOnlyCoveredWaitsForATouch() {
        for (soundsFirst in listOf(true, false)) {
            val bubble = bubbleOf(alpha)
            if (soundsFirst) emergencyFrom(alpha)
            bubble.toBack()
            if (!soundsFirst) emergencyFrom(alpha)
            passes(3_000)
            bubble.toFront()
            passes(3_000)
            assertSoundsOn("uncovered")
            bubble.get().touch()
            assertStopped("touched")
            nextPhone(bubble)
        }
    }

    @Test
    fun aBubbleThatComesBackWhenTheScreenDoesWaitsForATouch() {
        for (delayMs in listOf(0L, 400L, 1_600L, 5_000L)) {
            val bubble = bubbleOf(alpha)
            screenOff()
            bubble.toBack()
            emergencyFrom(alpha)
            screenOn(locked = false)
            passes(delayMs)
            bubble.toFront()
            passes(2_500)
            assertSoundsOn("$delayMs ms after the screen")
            nextPhone(bubble)
        }
    }

    @Test
    fun openingItsBubbleAfterThePhoneSleptStopsItHoweverSoon() {
        for (delayMs in listOf(0L, 400L, 3_000L)) {
            val bubble = bubbleOf(alpha)
            screenOff()
            bubble.toBack()
            emergencyFrom(alpha)
            screenOn(locked = true)
            unlocked()
            passes(delayMs)
            assertSoundsOn("bubble closed")
            bubbleTapped(alpha)
            bubble.toFront()
            assertStopped("bubble opened $delayMs ms after the unlock")
            nextPhone(bubble)
        }
    }

    @Test
    fun comingBackToItsChatFromAnotherAppStopsIt() {
        val main = mainOn("/bots/alpha")
        main.userLeaving().toBack()
        emergencyFrom(alpha)
        assertSoundsOn("in another app")
        main.toFront()
        assertStopped("back in front")
    }

    @Test
    fun comingBackThroughTheListOfRecentAppsStopsIt() {
        val main = mainOn("/bots/alpha")
        main.topActivityResumed(false)
        emergencyFrom(alpha)
        main.topActivityResumed(true)
        assertStopped("chosen from the list")
    }

    @Test
    fun choosingItsChatInThePageStopsItHoweverSlowThePageIs() {
        for (from in listOf("/bots", "/bots/beta", "/bots/alpha/pages/example")) {
            for (waitMs in listOf(0L, 5_200L)) {
                for (open in listOf<() -> ActivityController<out Activity>>({ mainOn(from) }, { bubbleOf(beta).also { it.get().pageGoesTo(from) } })) {
                    val w = open()
                    emergencyFrom(alpha)
                    w.get().clicks(from, "/bots/alpha")
                    assertSoundsOn("chosen on $from, not there yet")
                    passes(waitMs)
                    w.get().pageGoesTo("/bots/alpha")
                    assertStopped("${w.get().javaClass.simpleName} from $from after $waitMs ms")
                    nextPhone(w)
                }
            }
        }
    }

    @Test
    fun aChoiceToldOfJustAfterThePageMovedStopsIt() {
        val main = mainOn("/bots")
        emergencyFrom(alpha)
        main.get().pageGoesTo("/bots/alpha")
        assertSoundsOn("moved")
        main.get().clicks("/bots", "/bots/alpha", sourceOrigin = "https://other.example")
        assertSoundsOn("another site says so")
        main.get().clicks("/bots", "/bots/alpha")
        assertStopped("chosen")
    }

    @Test
    fun backToItsChatStopsIt() {
        for (from in listOf("/bots/beta", "/bots/alpha/pages/example")) {
            for (open in listOf<() -> ActivityController<out Activity>>({ mainOn(from) }, { bubbleOf(beta).also { it.get().pageGoesTo(from) } })) {
                val w = open()
                emergencyFrom(alpha)
                w.get().goBackInPage(from, "/bots/alpha")
                assertStopped("${w.get().javaClass.simpleName} back from $from")
                nextPhone(w)
            }
        }
    }

    // A touch that opens nothing.

    @Test
    fun scrollingAnotherChatDoesNotLetARedirectStopIt() {
        for (open in listOf<() -> ActivityController<out Activity>>({ mainOn("/bots/beta") }, { bubbleOf(beta) })) {
            val w = open()
            emergencyFrom(alpha)
            w.get().touch(draggedPx = 200f)
            passes(900)
            w.get().pageGoesTo("/bots/alpha")
            assertSoundsOn("${w.get().javaClass.simpleName}, redirect after a scroll")
            nextPhone(w)
        }
    }

    @Test
    fun choosingAnotherChatDoesNotLetARedirectStopIt() {
        val main = mainOn("/bots")
        emergencyFrom(alpha)
        main.get().clicks("/bots", "/bots/beta")
        main.get().pageGoesTo("/bots/alpha")
        assertSoundsOn("sent elsewhere")
    }

    @Test
    fun theQuietForBarIsNotTheChat() {
        val main = mainOn("/bots/beta")
        if (!BuildConfig.BOTS_ONLY) QuietForBar(main.get()).onResume()
        passes(100)
        val bar = main.get().findViewById<View>(R.id.quiet_text)
        emergencyFrom(alpha)
        main.get().touch(bar)
        passes(900)
        main.get().pageGoesTo("/bots/alpha")
        assertSoundsOn("the bar, then a redirect")

        main.toBack()
        main.toFront()
        main.get().touch(bar)
        assertSoundsOn("the bar after an unclear return")
        main.get().touch()
        assertStopped("the chat")
    }

    @Test
    fun aDocumentOfItsBotIsNotItsChat() {
        for (open in listOf<() -> ActivityController<out Activity>>({ mainOn("/bots/alpha/pages/example") }, { bubbleOf(alpha).also { it.get().pageGoesTo("/bots/alpha/pages/example") } })) {
            val w = open()
            w.userLeaving().toBack()
            emergencyFrom(alpha)
            w.toFront()
            w.get().touch()
            assertSoundsOn("${w.get().javaClass.simpleName}, back to the document")
            w.get().clicks("/bots/alpha/pages/example", "/bots/alpha")
            w.get().pageGoesTo("/bots/alpha")
            assertStopped("${w.get().javaClass.simpleName}, on to the chat")
            nextPhone(w)
        }
    }

    // Any app can start MainActivity; only Android and the app itself reach its notices' own name.

    @Test
    fun anotherAppThatStartsThisOneDoesNotStopIt() {
        val main = mainOn("/bots/alpha")
        main.userLeaving().toBack()
        emergencyFrom(alpha)
        val forged = Intent(app, MainActivity::class.java)
            .putExtra(MainActivity.EXTRA_NOTIFICATION_ID, emergencyId(alpha))
            .putExtra(MainActivity.EXTRA_CONVERSATION_ID, alpha)
            .putExtra(MainActivity.EXTRA_EVENT_IDS, longArrayOf(nextId - 1))
            .putExtra(MainActivity.EXTRA_TARGET_URL, "$server/bots/alpha")
        val plain = Intent(app, MainActivity::class.java).setAction(Intent.ACTION_MAIN).addCategory(Intent.CATEGORY_LAUNCHER)
        for ((name, intent) in listOf("plain" to plain, "forged" to forged)) {
            main.newIntent(intent).toFront()
            main.get().pageGoesTo("/bots/alpha")
            assertSoundsOn("$name, running")
            main.userLeaving().toBack()
            val fresh = Robolectric.buildActivity(MainActivity::class.java, Intent(intent)).setup()
            fresh.get().pageGoesTo("/bots/alpha")
            assertSoundsOn("$name, a new window")
            fresh.pause().stop().destroy()
        }
        main.newIntent(plain).toFront()
        main.get().touch()
        assertStopped("a touch in the chat")
    }

    @Test
    fun onlyTheAppsOwnNameForNoticesIsClosedToOtherApps() {
        val pm = app.packageManager
        fun info(name: String) = pm.getActivityInfo(android.content.ComponentName(app.packageName, name), 0)
        assertFalse(info(MainActivity.NOTICE_OPEN).exported)
        assertEquals(MainActivity::class.java.name, info(MainActivity.NOTICE_OPEN).targetActivity)
        assertFalse(info(BubbleActivity::class.java.name).exported)
        emergencyFrom(alpha)
        assertEquals(MainActivity.NOTICE_OPEN, shadowOf(notice(alpha).contentIntent).savedIntent.component?.className)
    }

    @Test
    fun itsShortcutStopsIt() {
        val main = mainOn("/bots")
        emergencyFrom(alpha)
        val shortcut = app.getSystemService(android.content.pm.ShortcutManager::class.java).dynamicShortcuts.single { it.id == alpha }
        main.pause().newIntent(shortcut.intent!!).resume()
        assertStopped("shortcut")
    }

    @Test
    fun thePageGoingToItsChatByItselfDoesNotStopIt() {
        val main = mainOn("/bots")
        emergencyFrom(alpha)
        main.get().pageGoesTo("/bots/alpha")
        assertSoundsOn("no touch")
    }

    @Test
    fun itsOwnTimeLimitStaysAsItWas() {
        mainOn("/bots/alpha")
        emergencyFrom(alpha)
        passes(QuietWindow.ALARM_DURATION_MS - 1_000)
        assertSoundsOn("24 seconds")
        passes(1_100)
        assertStopped("25 seconds")
        assertTrue("the notice stays", notice(alpha) != null)
    }
}
