package com.zachlatta.intelligence

import android.Manifest
import android.app.Application
import android.app.Dialog
import android.graphics.Rect
import android.os.Looper
import android.view.View
import android.view.ViewGroup
import android.webkit.WebView
import android.widget.EditText
import android.widget.ScrollView
import android.widget.TextView
import androidx.appcompat.app.AppCompatActivity
import org.junit.Assert.assertEquals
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

            AppPrefs(app).serverUrl = ""
            checked("settings, first run", Robolectric.buildActivity(SettingsActivity::class.java).setup().get().findViewById(android.R.id.content))
            AppPrefs(app).serverUrl = "https://example.com"
            val settings = Robolectric.buildActivity(SettingsActivity::class.java).setup().get()
            checked("settings", settings.findViewById(android.R.id.content))

            val main = mainWithBar()
            checked("bar", main.findViewById(R.id.main_root))
            main.findViewById<View>(R.id.quiet_text).performClick()
            checked("choices", shownDialog())
            choice(shownDialog(), 0).performClick()
            idle()
            checked("bar while quiet", main.findViewById(R.id.main_root))
            urgentNotice(1)
            main.findViewById<View>(R.id.quiet_end).performClick()
            idle()
            checked("ended", shownDialog())
            ShadowDialog.reset()
        }
    }

    private fun mainWithBar(): AppCompatActivity {
        val main = Robolectric.buildActivity(MainActivity::class.java).setup().get()
        if (!BuildConfig.BOTS_ONLY) QuietForBar(main).onResume() // only the Bots app shows it by itself
        idle()
        return main
    }

    private fun idle() = shadowOf(Looper.getMainLooper()).idle()

    private fun shownDialog(): View {
        idle()
        val dialog: Dialog = ShadowDialog.getLatestDialog()
        assertTrue(dialog.isShowing)
        return dialog.window!!.decorView
    }

    private fun choice(dialog: View, index: Int): View =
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
            mainWithBar().findViewById<View>(R.id.quiet_end).performClick()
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
        mainWithBar().findViewById<View>(R.id.quiet_end).performClick()
        idle()
        assertEquals(
            "Quiet time ended, but it is night: 1 unread urgent notice sounds at $at.",
            saidInDialog()?.replace('\u202f', ' '),
        )
    }

    private fun saidInDialog(): String? = ShadowDialog.getLatestDialog()?.takeIf { it.isShowing }?.window?.decorView
        ?.findViewById<TextView>(android.R.id.message)?.text?.toString()
}
