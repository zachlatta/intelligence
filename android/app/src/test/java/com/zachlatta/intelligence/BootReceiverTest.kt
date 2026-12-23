package com.zachlatta.intelligence

import android.app.ForegroundServiceStartNotAllowedException
import android.content.ComponentName
import android.content.Context
import android.content.ContextWrapper
import android.content.Intent
import android.content.SharedPreferences
import org.junit.Assert.assertEquals
import org.junit.Test
import org.w3c.dom.Element
import java.io.File
import javax.xml.parsers.DocumentBuilderFactory

class BootReceiverTest {

    private val logged = mutableListOf<Throwable>()
    private val restored = mutableListOf<String>()
    private val tzChanged = mutableListOf<Boolean>()
    private val receiver = BootReceiver(
        logRefusal = { _, e -> logged.add(e) },
        onRestore = { _, action -> restored.add(action) },
        onTimezoneChange = { _ -> tzChanged.add(true) },
    )

    @Test
    fun startsTheServiceAfterBootAndAfterAnAppUpdate() {
        for (action in listOf(Intent.ACTION_BOOT_COMPLETED, Intent.ACTION_MY_PACKAGE_REPLACED)) {
            val context = FakeContext("https://intelligence.example.com")
            receiver.onReceive(context, FakeIntent(action))
            assertEquals(action, 1, context.starts)
        }
        assertEquals(emptyList<Throwable>(), logged)
    }

    @Test
    fun ignoresEveryOtherAction() {
        val others = listOf(
            null,
            "",
            Intent.ACTION_LOCKED_BOOT_COMPLETED,
            Intent.ACTION_PACKAGE_REPLACED,
            Intent.ACTION_PACKAGE_ADDED,
            Intent.ACTION_USER_PRESENT,
        )
        for (action in others) {
            val context = FakeContext("https://intelligence.example.com")
            receiver.onReceive(context, FakeIntent(action))
            assertEquals("$action", 0, context.starts)
        }
    }

    @Test
    fun startsNothingWithoutAServerUrl() {
        for (action in listOf(Intent.ACTION_BOOT_COMPLETED, Intent.ACTION_MY_PACKAGE_REPLACED)) {
            for (url in listOf("", "  ")) {
                val context = FakeContext(url)
                receiver.onReceive(context, FakeIntent(action))
                assertEquals("$action '$url'", 0, context.starts)
            }
        }
    }

    @Test
    fun logsARefusedStartInsteadOfCrashing() {
        for (action in listOf(Intent.ACTION_BOOT_COMPLETED, Intent.ACTION_MY_PACKAGE_REPLACED)) {
            val refusals = listOf(
                ForegroundServiceStartNotAllowedException("refused"),
                SecurityException("refused"),
                IllegalStateException("refused"),
            )
            for (refusal in refusals) {
                logged.clear()
                receiver.onReceive(FakeContext("https://intelligence.example.com", refusal), FakeIntent(action))
                assertEquals(action, listOf<Throwable>(refusal), logged)
            }
        }
    }

    @Test
    fun manifestRegistersBootUpdateAndTimeChanges() {
        val manifest = DocumentBuilderFactory.newInstance().newDocumentBuilder()
            .parse(File("src/main/AndroidManifest.xml"))
        val receivers = manifest.getElementsByTagName("receiver")
        val boot = (0 until receivers.length).map { receivers.item(it) as Element }
            .single { it.getAttribute("android:name") == ".BootReceiver" }
        val actions = boot.getElementsByTagName("action")
        assertEquals(
            setOf(
                Intent.ACTION_BOOT_COMPLETED,
                Intent.ACTION_MY_PACKAGE_REPLACED,
                Intent.ACTION_TIMEZONE_CHANGED,
                Intent.ACTION_TIME_CHANGED,
            ),
            (0 until actions.length).map { (actions.item(it) as Element).getAttribute("android:name") }.toSet(),
        )
    }

    @Test
    fun handlesTimezoneAndTimeChangesWithoutStartingService() {
        for (action in listOf(Intent.ACTION_TIMEZONE_CHANGED, Intent.ACTION_TIME_CHANGED)) {
            tzChanged.clear()
            val context = FakeContext("https://intelligence.example.com")
            receiver.onReceive(context, FakeIntent(action))
            assertEquals(action, 0, context.starts)
            assertEquals(action, 1, tzChanged.size)
        }
    }

    @Test
    fun serviceStartForegroundSafeCatchesRefusalWithoutCrashing() {
        for (refusal in listOf(
            ForegroundServiceStartNotAllowedException("blocked"),
            SecurityException("denied"),
            IllegalStateException("background"),
        )) {
            var caught: Throwable? = null
            val ok = NotificationStreamService.startForegroundSafe(
                startForeground = { throw refusal },
                onRefused = { caught = it },
            )
            assertEquals(false, ok)
            assertEquals(refusal, caught)
        }
    }
}

private class FakeIntent(private val fakeAction: String?) : Intent() {
    override fun getAction(): String? = fakeAction
}

/** Runs the receiver's real start path: a saved server URL, and a count of service starts. */
private class FakeContext(
    private val serverUrl: String,
    private val refusal: RuntimeException? = null,
) : ContextWrapper(null) {
    var starts = 0

    override fun getApplicationContext(): Context = this

    override fun getSharedPreferences(name: String?, mode: Int): SharedPreferences = FakePrefs(serverUrl)

    override fun startForegroundService(service: Intent?): ComponentName? = countStart()

    // ContextCompat calls this one instead when SDK_INT is 0, as it is in local unit tests.
    override fun startService(service: Intent?): ComponentName? = countStart()

    private fun countStart(): ComponentName? {
        refusal?.let { throw it }
        starts++
        return null
    }
}

private class FakePrefs(private val serverUrl: String) : SharedPreferences {
    override fun getString(key: String?, defValue: String?): String? =
        if (key == "server_url") serverUrl else defValue

    override fun getAll(): MutableMap<String, *> = mutableMapOf<String, Any>()
    override fun getStringSet(key: String?, defValues: MutableSet<String>?): MutableSet<String>? = defValues
    override fun getInt(key: String?, defValue: Int): Int = defValue
    override fun getLong(key: String?, defValue: Long): Long = defValue
    override fun getFloat(key: String?, defValue: Float): Float = defValue
    override fun getBoolean(key: String?, defValue: Boolean): Boolean = defValue
    override fun contains(key: String?): Boolean = key == "server_url"
    override fun edit(): SharedPreferences.Editor = throw UnsupportedOperationException()
    override fun registerOnSharedPreferenceChangeListener(l: SharedPreferences.OnSharedPreferenceChangeListener?) = Unit
    override fun unregisterOnSharedPreferenceChangeListener(l: SharedPreferences.OnSharedPreferenceChangeListener?) = Unit
}
