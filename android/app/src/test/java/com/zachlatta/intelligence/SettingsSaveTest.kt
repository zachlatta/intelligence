package com.zachlatta.intelligence

import android.app.Application
import android.widget.CheckBox
import android.widget.EditText
import android.widget.TextView
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Before
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config

/** Saving Settings replaces the notification stream only when what the stream was opened with changed. */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
class SettingsSaveTest {
    private val app: Application get() = RuntimeEnvironment.getApplication()

    @Before
    fun setUp() {
        AppPrefs(app).apply {
            serverUrl = "https://example.com"
            suppressPhoneWebPush = false
            quietStartMinutes = 23 * 60
            quietEndMinutes = 8 * 60
        }
        // A new process: the app's singleton keeps the last test's.
        AlertRuntime::class.java.getDeclaredField("instance").apply { isAccessible = true }.set(null, null)
    }

    /** Opens Settings, does [edit], taps [button], and gives the actions of the service starts that follow. */
    private fun startsAfter(button: Int = R.id.btn_save_open, edit: (SettingsActivity) -> Unit): List<String?> {
        val settings = Robolectric.buildActivity(SettingsActivity::class.java).setup().get()
        while (shadowOf(app).nextStartedService != null) Unit
        edit(settings)
        settings.findViewById<TextView>(button).performClick()
        return generateSequence { shadowOf(app).nextStartedService }.map { it.action }.toList()
    }

    private fun SettingsActivity.type(id: Int, text: String) = findViewById<EditText>(id).setText(text)

    @Test
    fun savingOnlyQuietHoursLeavesTheStreamAlone() {
        val starts = startsAfter { it.type(R.id.input_quiet_start, "22:15") }
        assertEquals("the service is only made sure of", listOf<String?>(null), starts)
        assertEquals(22 * 60 + 15, AppPrefs(app).quietStartMinutes)
    }

    @Test
    fun savingTheSameServerWrittenAnotherWayLeavesTheStreamAlone() {
        for (same in listOf("https://example.com", " https://example.com/ ", "example.com", "HTTPS://example.com/bots")) {
            assertEquals(same, listOf<String?>(null), startsAfter { it.type(R.id.input_server_url, same) })
        }
    }

    @Test
    fun savingAnotherServerReplacesTheStream() {
        val starts = startsAfter { it.type(R.id.input_server_url, "https://other.example.com") }
        assertEquals(listOf<String?>(NotificationStreamService.ACTION_RECONNECT), starts)
        assertEquals("https://other.example.com", AppPrefs(app).serverUrl)
    }

    @Test
    fun theFirstServerReplacesTheStream() {
        AppPrefs(app).serverUrl = ""
        val starts = startsAfter { it.type(R.id.input_server_url, "https://example.com") }
        assertEquals(listOf<String?>(NotificationStreamService.ACTION_RECONNECT), starts)
    }

    @Test
    fun savingPushSuppressionReplacesTheStreamBothWays() {
        for (suppress in listOf(true, false)) {
            val starts = startsAfter { it.findViewById<CheckBox>(R.id.checkbox_suppress_web_push).isChecked = suppress }
            assertEquals(listOf<String?>(NotificationStreamService.ACTION_RECONNECT), starts)
            assertEquals(suppress, AppPrefs(app).suppressPhoneWebPush)
        }
    }

    @Test
    fun reconnectAlwaysReplacesTheStream() {
        assertEquals(
            listOf<String?>(NotificationStreamService.ACTION_RECONNECT),
            startsAfter(R.id.btn_reconnect) {},
        )
    }

    @Test
    fun whatCannotBeSavedStartsNothing() {
        assertEquals(emptyList<String?>(), startsAfter { it.type(R.id.input_quiet_end, "25:00") })
        assertEquals(emptyList<String?>(), startsAfter { it.type(R.id.input_server_url, "ftp://example.com") })
        assertEquals("https://example.com", AppPrefs(app).serverUrl)
        assertNull(shadowOf(app).nextStartedService)
    }

    /** WebView and its cookie store end the app on such an address, and Android then starts the service again. */
    @Test
    fun anImpossiblePortIsNotAServer() {
        for (port in listOf("0", "65536", "99999")) {
            val address = "https://example.com:$port"
            assertNull(address, UrlNormalizer.normalizeServerUrl(address))
            assertEquals(address, emptyList<String?>(), startsAfter { it.type(R.id.input_server_url, address) })
        }
        for (port in listOf("1", "8443", "65535")) {
            assertEquals("https://example.com:$port", UrlNormalizer.normalizeServerUrl("https://example.com:$port"))
        }
        assertEquals("https://example.com", AppPrefs(app).serverUrl)
    }

    @Test
    fun anImpossibleServerSavedByAnOlderVersionCountsAsNone() {
        AppPrefs(app).serverUrl = "https://example.com:99999"
        assertEquals("", AppPrefs(app).serverUrl)
        NotificationStreamService.start(app)
        assertNull("no service that would only crash", shadowOf(app).nextStartedService)
    }
}
