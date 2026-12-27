package com.zachlatta.intelligence

import android.Manifest
import android.app.Application
import android.app.Dialog
import android.content.Context
import android.content.res.Configuration
import android.graphics.Insets
import android.graphics.Rect
import android.os.Looper
import android.os.SystemClock
import android.provider.Settings
import android.text.format.DateFormat
import android.view.View
import android.view.ViewGroup
import android.view.WindowInsets
import android.webkit.WebView
import android.widget.EditText
import android.widget.ScrollView
import android.widget.TextView
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotSame
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.GraphicsMode
import org.robolectric.shadows.ShadowDialog
import org.robolectric.shadows.ShadowToast
import java.time.Duration
import java.time.Instant
import java.util.Date

/**
 * The app's own screens, laid out on a small phone at normal and at 200% text: what can be tapped is at
 * least 48dp high and wide, no text is cut and nothing lies over anything else.
 */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], qualifiers = "w360dp-h640dp-xhdpi")
@GraphicsMode(GraphicsMode.Mode.NATIVE)
class ScreensTest {
    private val app: Application get() = RuntimeEnvironment.getApplication()

    @Before
    fun setUp() {
        shadowOf(app).grantPermissions(Manifest.permission.POST_NOTIFICATIONS, Manifest.permission.RECORD_AUDIO)
        AppPrefs(app).apply {
            serverUrl = "https://example.com"
            quietStartMinutes = 0 // no night: the tests run at any hour
            quietEndMinutes = 0
        }
        // A new process: the app's singleton keeps the last test's.
        AlertRuntime::class.java.getDeclaredField("instance").apply { isAccessible = true }.set(null, null)
    }

    /** The screens by name, each built anew at [fontScale]. */
    private fun eachScreen(check: (String, View) -> Unit) {
        for (fontScale in listOf(1f, 2f)) {
            RuntimeEnvironment.setFontScale(fontScale)
            fun checked(name: String, root: View) = check("$name at ${(fontScale * 100).toInt()}%", root)

            for (kind in RestartPolicy.Trouble.entries) checked("cover, $kind", restartScreen(kind))
            AppPrefs(app).serverUrl = ""
            checked("settings, first run", Robolectric.buildActivity(SettingsActivity::class.java).setup().get().findViewById(android.R.id.content))
            AppPrefs(app).serverUrl = "https://example.com"
            val settings = Robolectric.buildActivity(SettingsActivity::class.java).setup().get()
            checked("settings", settings.findViewById(android.R.id.content))

            val main = Robolectric.buildActivity(MainActivity::class.java).setup().get()
            checked("main", main.findViewById(R.id.main_web_host))
            if (!BuildConfig.BOTS_ONLY) continue
            settings.findViewById<View>(R.id.quiet_text).performClick()
            checked("choices", shownDialog())
            choice(shownDialog(), 0).performClick()
            idle()
            checked("settings while quiet", settings.findViewById(android.R.id.content))
            urgentNotice(1)
            settings.findViewById<View>(R.id.quiet_end).performClick()
            idle()
            checked("ended", shownDialog())
            ShadowDialog.reset()
        }
    }

    private fun idle() = shadowOf(Looper.getMainLooper()).idle()

    @Test
    fun mainHasNoQuietControl() {
        val main = Robolectric.buildActivity(MainActivity::class.java).setup().get()
        assertNull(main.findViewById<View>(R.id.quiet_text))
        assertNull(main.findViewById<View>(R.id.quiet_end))
    }

    @Test
    fun webViewFillsTheSafeAreaAcrossKeyboardAndRotationChanges() {
        val main = Robolectric.buildActivity(MainActivity::class.java).setup().get()
        val root = main.findViewById<ViewGroup>(android.R.id.content).getChildAt(0) as ViewGroup
        val web = main.findViewById<WebView>(R.id.main_webview)
        // Robolectric has no browser engine to measure a WebView. Lay out a normal view
        // in its exact slot, with the WebView's own margins and size from the XML.
        val host = web.parent as ViewGroup
        val page = View(main)
        val index = host.indexOfChild(web)
        host.removeView(web)
        host.addView(page, index, web.layoutParams)
        fun check(width: Int, height: Int, bars: Insets, cutout: Insets, keyboard: Int, expected: Rect) {
            val insets = WindowInsets.Builder()
                .setInsets(WindowInsets.Type.systemBars(), bars)
                .setInsets(WindowInsets.Type.displayCutout(), cutout)
                .setInsets(WindowInsets.Type.ime(), Insets.of(0, 0, 0, keyboard))
                .build()
            assertTrue(root.dispatchApplyWindowInsets(insets).isConsumed)
            fun exact(px: Int) = View.MeasureSpec.makeMeasureSpec(px, View.MeasureSpec.EXACTLY)
            root.measure(exact(width), exact(height))
            root.layout(0, 0, width, height)
            val bounds = Rect(0, 0, page.width, page.height)
            root.offsetDescendantRectToMyCoords(page, bounds)
            assertEquals(expected, bounds)
        }
        val portrait = Insets.of(0, 48, 0, 32)
        val notch = Insets.of(0, 72, 0, 0)
        check(720, 1280, portrait, Insets.NONE, 0, Rect(0, 48, 720, 1248))
        check(720, 1280, portrait, notch, 500, Rect(0, 72, 720, 780))
        check(720, 1280, portrait, notch, 0, Rect(0, 72, 720, 1248))
        check(1280, 720, Insets.of(0, 36, 48, 0), Insets.of(72, 0, 0, 0), 300, Rect(72, 36, 1232, 420))
        check(1280, 720, Insets.of(48, 36, 0, 0), Insets.of(0, 0, 72, 0), 0, Rect(48, 36, 1208, 720))
        check(720, 1280, portrait, Insets.NONE, 0, Rect(0, 48, 720, 1248))
    }

    @Test
    fun onlyBotsSettingsOffersQuietTimeJustBelowQuietHours() {
        val settings = Robolectric.buildActivity(SettingsActivity::class.java).setup().get()
        val text = settings.findViewById<TextView>(R.id.quiet_text)
        val end = settings.findViewById<View>(R.id.quiet_end)
        if (!BuildConfig.BOTS_ONLY) {
            assertNull(text)
            assertNull(end)
            return
        }
        assertTrue("Quiet for is visible in Bots Settings", text?.isShown == true)
        val times = settings.findViewById<View>(R.id.input_quiet_end).parent as View
        val form = times.parent as ViewGroup
        assertEquals(form.getChildAt(form.indexOfChild(times) + 1), text.parent)
        val coordinator = AlertRuntime.coordinator(app)
        for ((index, hours) in listOf(1, 2, 4).withIndex()) {
            assertEquals(settings.getString(R.string.quiet_for), text.text.toString())
            assertEquals(View.GONE, end.visibility)
            text.performClick()
            val button = choice(shownDialog(), index)
            assertTrue(button.text.startsWith("$hours hour"))
            val before = System.currentTimeMillis()
            button.performClick()
            val until = requireNotNull(coordinator.quietUntil())
            val start = until.minus(Duration.ofHours(hours.toLong())).toEpochMilli()
            assertTrue(start in before..System.currentTimeMillis())
            val clock = DateFormat.getTimeFormat(settings).format(Date.from(until))
            assertEquals(settings.getString(R.string.quiet_for_on, clock), text.text.toString())
            assertTrue(end.isShown)
            end.performClick()
            assertNull(coordinator.quietUntil())
            assertEquals(View.GONE, end.visibility)
        }
    }

    @Test
    fun versionEightQuietTimeExpiresWhileSettingsIsOpenOrPaused() {
        // Seed the exact file, key and three numbers written by version 8 before the update.
        val prefs = app.getSharedPreferences("intelligence_alerts_store", Context.MODE_PRIVATE)
        val deadline = System.currentTimeMillis() + 60_000
        val uptime = SystemClock.elapsedRealtime() + 60_000
        val boot = Settings.Global.getInt(app.contentResolver, Settings.Global.BOOT_COUNT, 0)
        prefs.edit().putString("quiet_for_v1", "$deadline $uptime $boot").apply()
        val coordinator = AlertRuntime.coordinator(app)
        urgentNotice(1)
        coordinator.onBootOrAppUpdate()
        assertEquals(Instant.ofEpochMilli(deadline), coordinator.quietUntil())
        val notice = ConversationNotifier.notificationIdFor("bot-example-1", AlertLevel.URGENT)
        assertNull(AlarmRinger.soundingSince(notice))
        val settings = Robolectric.buildActivity(SettingsActivity::class.java).setup()
        val end = settings.get().findViewById<View>(R.id.quiet_end)
        if (BuildConfig.BOTS_ONLY) assertTrue(end?.isShown == true)
        shadowOf(Looper.getMainLooper()).idleFor(Duration.ofSeconds(61))
        assertNull(coordinator.quietUntil())
        // Deliver the scheduled wake as Android would. Only Robolectric's phone rings.
        coordinator.onMorningAlarmFired()
        try {
            assertTrue(AlarmRinger.soundingSince(notice) != null)
        } finally {
            AlarmRinger.stop(notice)
        }
        if (BuildConfig.BOTS_ONLY) {
            assertEquals(View.GONE, end.visibility)
            coordinator.startQuietFor(1)
            settings.pause().resume()
            assertTrue(end.isShown)
            settings.pause()
            shadowOf(Looper.getMainLooper()).idleFor(Duration.ofMinutes(61))
            assertEquals("no UI refresh while paused", View.VISIBLE, end.visibility)
            settings.resume()
            assertEquals(View.GONE, end.visibility)
        }
        settings.pause().stop().destroy()
    }

    private fun shownDialog(): View {
        idle()
        val dialog: Dialog = ShadowDialog.getLatestDialog()
        assertTrue(dialog.isShowing)
        return dialog.window!!.decorView
    }

    @Test
    fun quietPickerSurvivesRotationAndClosesWithSettings() {
        rotateWithQuietDialog(R.id.quiet_text) {
            for ((index, hours) in listOf(1, 2, 4).withIndex()) {
                assertTrue(choice(shownDialog(), index).text.startsWith("$hours hour"))
            }
        }
    }

    @Test
    fun quietEndMessageSurvivesRotationAndClosesWithSettings() {
        AlertRuntime.coordinator(app).startQuietFor(1)
        urgentNotice(1)
        urgentNotice(2)
        rotateWithQuietDialog(R.id.quiet_end) {
            assertEquals("Quiet time ended. 2 urgent notices came and are unread. They will not ring later.", saidInDialog())
        }
    }

    private fun rotateWithQuietDialog(control: Int, checkDialog: () -> Unit) {
        val settings = Robolectric.buildActivity(SettingsActivity::class.java).setup()
        val original = settings.get()
        val landscape = Configuration(original.resources.configuration).apply {
            orientation = Configuration.ORIENTATION_LANDSCAPE
            screenWidthDp = 640
            screenHeightDp = 360
        }
        if (!BuildConfig.BOTS_ONLY) {
            settings.configurationChange(landscape)
            assertNull(settings.get().findViewById<View>(control))
            settings.pause().stop().destroy()
            return
        }
        original.findViewById<View>(control).performClick()
        idle()
        val before = ShadowDialog.getLatestDialog()
        assertTrue(before.isShowing)
        checkDialog()
        settings.configurationChange(landscape)
        idle()
        assertTrue(original.isDestroyed)
        val after = ShadowDialog.getLatestDialog()
        assertNotSame(before, after)
        assertFalse("the old Settings window must close", before.isShowing)
        assertTrue(after.isShowing)
        checkDialog()
        settings.pause().stop().destroy()
        idle()
        assertFalse("the restored window must close too", after.isShowing)
    }

    private fun choice(dialog: View, index: Int): TextView =
        views(dialog).filterIsInstance<TextView>().filter { it.isClickable && it.text.contains("until") }[index]

    private fun urgentNotice(id: Long) = AlertRuntime.coordinator(app).onNotificationEvent(
        NotificationEvent(
            id = id, kind = "bot_alert", conversationId = "bot-example-$id", conversationTitle = "Example Bot",
            title = "Example Bot", body = "Example notice", url = "/bots/example-$id", tag = "bot-example-$id",
            urgency = "urgent", alertLevel = "", createdAtMs = System.currentTimeMillis(),
        ),
    )

    private fun views(root: View): List<View> {
        val seen = mutableListOf<View>()
        fun visit(v: View) {
            if (v.visibility != View.VISIBLE) return
            seen += v
            // The web page's own content is not the app's.
            if (v is ViewGroup && v !is WebView) for (i in 0 until v.childCount) visit(v.getChildAt(i))
        }
        visit(root)
        return seen
    }

    private fun name(v: View): String =
        if (v.id > 0) runCatching { v.resources.getResourceEntryName(v.id) }.getOrDefault("view") else (v as? TextView)?.text.toString()

    @Test
    fun whatCanBeTappedIsAtLeast48dp() {
        val small = mutableListOf<String>()
        eachScreen { screen, root ->
            val px = 48 * root.resources.displayMetrics.density
            for (v in views(root)) {
                if (v is WebView || !(v.isClickable || v is EditText)) continue
                if (v.height < px || v.width < px) small += "$screen: ${name(v)} ${v.width}x${v.height}px of ${px.toInt()}"
            }
        }
        assertEquals(emptyList<String>(), small)
    }

    @Test
    fun noTextIsCutAndNothingOverlaps() {
        val wrong = mutableListOf<String>()
        eachScreen { screen, root ->
            for (v in views(root)) {
                if (v is EditText && !v.hint.isNullOrEmpty()) {
                    val room = v.width - v.compoundPaddingLeft - v.compoundPaddingRight
                    val needs = v.paint.measureText(v.hint.toString())
                    if (needs > room) wrong += "$screen: the hint of ${name(v)} needs ${needs.toInt()}px, has $room"
                }
                if (v is TextView && v.text.isNotEmpty()) {
                    val layout = v.layout ?: continue
                    val room = v.height - v.compoundPaddingTop - v.compoundPaddingBottom
                    if (layout.height > room) wrong += "$screen: ${name(v)} needs ${layout.height}px, has $room"
                    if ((0 until layout.lineCount).any { layout.getEllipsisCount(it) > 0 }) wrong += "$screen: ${name(v)} ends in …"
                    val width = v.width - v.compoundPaddingLeft - v.compoundPaddingRight
                    if (v !is EditText && (0 until layout.lineCount).any { layout.getLineMax(it) > width + 1 }) {
                        wrong += "$screen: ${name(v)} is wider than its place"
                    }
                }
                val parent = v.parent
                if (parent is ViewGroup && parent !is ScrollView && v.height > 0 && v.bottom > parent.height) {
                    wrong += "$screen: ${name(v)} is cut at the bottom, ${v.bottom} of ${parent.height}px"
                }
                if (v is android.widget.LinearLayout) wrong += overlaps(screen, v)
            }
        }
        assertEquals(emptyList<String>(), wrong)
    }

    /** The cover of a page that did not load, in a window as small as a bubble with the keyboard open. */
    private fun restartScreen(kind: RestartPolicy.Trouble): View {
        val activity = Robolectric.buildActivity(MainActivity::class.java).setup().get()
        val web = activity.findViewById<WebView>(R.id.main_webview)
        val screen = RestartScreen(activity, web, { "https://example.com" }, {}, {})
        screen.failed(kind, RestartPolicy.Request("https://example.com/workflows", mainPage = true, method = "GET"))
        val cover = activity.findViewById<View>(R.id.restart_screen)
        val px = activity.resources.displayMetrics.density
        cover.measure(
            View.MeasureSpec.makeMeasureSpec((300 * px).toInt(), View.MeasureSpec.EXACTLY),
            View.MeasureSpec.makeMeasureSpec((240 * px).toInt(), View.MeasureSpec.EXACTLY),
        )
        cover.layout(0, 0, cover.measuredWidth, cover.measuredHeight)
        return cover
    }

    private fun overlaps(screen: String, group: ViewGroup): List<String> {
        val shown = (0 until group.childCount).map(group::getChildAt).filter { it.visibility == View.VISIBLE && it.height > 0 }
        fun box(v: View) = Rect(v.left, v.top, v.right, v.bottom)
        return shown.flatMapIndexed { i, a ->
            shown.drop(i + 1).filter { Rect.intersects(box(a), box(it)) }.map { "$screen: ${name(a)} and ${name(it)} overlap" }
        }
    }

    @Test
    fun endingQuietTimeEarlySaysThatTheUnreadNoticesWillNotRingLater() {
        for ((came, words) in listOf(
            0 to "Quiet time ended.",
            1 to "Quiet time ended. 1 urgent notice came and is unread. It will not ring later.",
            2 to "Quiet time ended. 2 urgent notices came and are unread. They will not ring later.",
        )) {
            ShadowDialog.reset()
            ShadowToast.reset()
            AlertRuntime.coordinator(app).startQuietFor(2)
            for (id in 1L..came) urgentNotice(came * 10 + id)
            val settings = Robolectric.buildActivity(SettingsActivity::class.java).setup().get()
            val end = settings.findViewById<View>(R.id.quiet_end)
            if (!BuildConfig.BOTS_ONLY) {
                assertNull(end)
                return
            }
            end.performClick()
            idle()
            if (came == 0) {
                assertEquals(words, ShadowToast.getTextOfLatestToast())
            } else {
                assertEquals("in a dialog, which is not cut", words, saidInDialog())
            }
        }
    }

    @Test
    fun endingQuietTimeEarlyAtNightSaysWhenTheUnreadNoticesSound() {
        val hour = java.time.LocalTime.now().hour // a night around now, at any hour of the day
        AppPrefs(app).apply {
            quietStartMinutes = (hour + 23) % 24 * 60
            quietEndMinutes = (hour + 2) % 24 * 60
        }
        AlertRuntime.coordinator(app).startQuietFor(1)
        urgentNotice(1)
        val at = "%d:00 %s".format(((hour + 2) % 24).let { if (it % 12 == 0) 12 else it % 12 }, if ((hour + 2) % 24 < 12) "AM" else "PM")
        val settings = Robolectric.buildActivity(SettingsActivity::class.java).setup().get()
        val end = settings.findViewById<View>(R.id.quiet_end)
        if (!BuildConfig.BOTS_ONLY) {
            assertNull(end)
            return
        }
        end.performClick()
        idle()
        assertEquals(
            "Quiet time ended, but it is night: 1 unread urgent notice sounds at $at.",
            saidInDialog()?.replace('\u202f', ' '),
        )
    }

    private fun saidInDialog(): String? = ShadowDialog.getLatestDialog()?.takeIf { it.isShowing }?.window?.decorView
        ?.findViewById<TextView>(android.R.id.message)?.text?.toString()
}
