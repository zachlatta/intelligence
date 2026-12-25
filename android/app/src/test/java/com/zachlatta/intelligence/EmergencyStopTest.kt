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
        for (name in listOf("AlertRuntime", "ScreenWake")) {
            val type = runCatching { Class.forName("com.zachlatta.intelligence.$name") }.getOrNull() ?: continue
            type.getDeclaredField("instance").apply { isAccessible = true }.set(null, null)
        }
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

    private fun Activity.touch() {
        val t = SystemClock.uptimeMillis()
        val down = MotionEvent.obtain(t, t, MotionEvent.ACTION_DOWN, 10f, 10f, 0)
        dispatchTouchEvent(down)
        down.recycle()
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
            window.pause().stop().destroy()
            app.getSystemService(NotificationManager::class.java).cancelAll()
            forgetProcess()
        }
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
        val old = Intent(app, MainActivity::class.java)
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
            Intent(app, MainActivity::class.java)
                .putExtra(MainActivity.EXTRA_TARGET_URL, "$server/bots/beta")
                .putExtra(MainActivity.EXTRA_NOTIFICATION_ID, emergencyId(beta))
                .putExtra(MainActivity.EXTRA_CONVERSATION_ID, beta),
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
        bubble.toBack() // closing a bubble is no "user leaving" for Android
        emergencyFrom(alpha)
        assertSoundsOn("closed")
        bubble.toFront()
        assertStopped("opened again")
    }

    @Test
    fun openingItsBubbleAfterThePhoneSleptStopsIt() {
        val bubble = bubbleOf(alpha)
        screenOff()
        bubble.toBack()
        emergencyFrom(alpha)
        screenOn(locked = true)
        unlocked()
        passes(3_000)
        assertSoundsOn("bubble closed")
        bubble.toFront()
        assertStopped("bubble opened")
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
    fun goingToItsChatByATapInThePageStopsIt() {
        for (from in listOf("/bots", "/bots/beta")) {
            val main = mainOn(from)
            emergencyFrom(alpha)
            main.get().touch()
            assertSoundsOn("a touch on $from")
            main.get().pageGoesTo("/bots/alpha")
            assertStopped("from $from")
        }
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
