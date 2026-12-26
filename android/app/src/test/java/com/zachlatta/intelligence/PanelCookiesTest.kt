package com.zachlatta.intelligence

import android.webkit.CookieManager
import android.webkit.ValueCallback
import android.webkit.WebView
import androidx.appcompat.app.AppCompatActivity
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.Implementation
import org.robolectric.annotation.Implements

/** A frame's cookies are taken only in the Bots app, and only on pages of the server it is set to. */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], shadows = [PanelCookiesTest.Cookies::class])
class PanelCookiesTest {
    private val server = "https://intelligence.example.com"

    @Test
    fun onlyTheBotsAppOnItsServer() {
        assertTrue(WebViewConfigurator.acceptsPanelCookies(true, server, "$server/bots"))
        assertTrue(WebViewConfigurator.acceptsPanelCookies(true, server, "https://INTELLIGENCE.example.com:443/bots/inbox"))
        assertFalse(WebViewConfigurator.acceptsPanelCookies(false, server, "$server/bots"))
        for (page in listOf(
            null, "", "about:blank", "data:text/html,x", "javascript:void(0)", "https://example.org/bots", "http://intelligence.example.com/bots",
            "https://intelligence.example.com:8443/bots", "https://intelligence.example.com.example.org/", "https://example.org/?u=$server",
        )) {
            assertFalse("$page", WebViewConfigurator.acceptsPanelCookies(true, server, page))
        }
        for (unset in listOf("", "  ", "not a server")) {
            assertFalse("server '$unset'", WebViewConfigurator.acceptsPanelCookies(true, unset, "$server/bots"))
        }
    }

    /** In each flavor, through the pages a WebView goes to. */
    @Test
    fun followsThePageAndTheServer() {
        val activity = Robolectric.buildActivity(ThemedActivity::class.java).create().get()
        var set = ""
        val web = WebView(activity)
        val configurator = WebViewConfigurator(activity, { set })
        fun taken(): Boolean = CookieManager.getInstance().acceptThirdPartyCookies(web)
        val client by lazy { shadowOf(web).webViewClient }
        val bots = BuildConfig.BOTS_ONLY

        configurator.configure(web)
        assertFalse("before a server is set", taken())
        client.onPageStarted(web, "$server/bots", null)
        assertFalse("with no server set", taken())

        set = server
        configurator.loadUrl("$server/bots")
        assertEquals("the first page asked for", bots, taken())
        client.onPageStarted(web, "https://example.org/", null)
        assertFalse("another site started", taken())
        client.onPageStarted(web, "$server/bots", null)
        assertEquals("back on the server", bots, taken())
        client.onPageFinished(web, "https://example.org/")
        assertFalse("another site finished", taken())
        client.onPageFinished(web, "$server/bots")
        assertEquals("the server finished", bots, taken())
        client.doUpdateVisitedHistory(web, "https://example.org/", false)
        assertFalse("another site's address", taken())
        client.doUpdateVisitedHistory(web, "$server/bots/inbox", false)
        assertEquals("from one chat to another", bots, taken())

        set = "https://other.example.com"
        client.onPageStarted(web, "$server/bots", null)
        assertFalse("the server before", taken())
        set = ""
        configurator.loadUrl("$server/bots")
        assertFalse("the server taken away", taken())
    }

    /** Robolectric's own CookieManager forgets what each WebView accepts. */
    @Implements(CookieManager::class)
    class Cookies {
        companion object {
            private val kept = object : CookieManager() {
                private val accepts = mutableMapOf<WebView, Boolean>()
                override fun setAcceptThirdPartyCookies(webview: WebView, accept: Boolean) { accepts[webview] = accept }
                override fun acceptThirdPartyCookies(webview: WebView): Boolean = accepts[webview] ?: true
                override fun setAcceptCookie(accept: Boolean) = Unit
                override fun acceptCookie(): Boolean = true
                override fun setCookie(url: String?, value: String?) = Unit
                override fun setCookie(url: String?, value: String?, callback: ValueCallback<Boolean>?) = Unit
                override fun getCookie(url: String?): String = ""
                @Deprecated("Deprecated in Java")
                override fun removeSessionCookie() = Unit
                override fun removeSessionCookies(callback: ValueCallback<Boolean>?) = Unit
                @Deprecated("Deprecated in Java")
                override fun removeAllCookie() = Unit
                override fun removeAllCookies(callback: ValueCallback<Boolean>?) = Unit
                override fun hasCookies(): Boolean = false
                @Deprecated("Deprecated in Java")
                override fun removeExpiredCookie() = Unit
                override fun flush() = Unit
            }

            @JvmStatic
            @Implementation
            fun getInstance(): CookieManager = kept
        }
    }

    class ThemedActivity : AppCompatActivity() {
        override fun onCreate(savedInstanceState: android.os.Bundle?) {
            setTheme(androidx.appcompat.R.style.Theme_AppCompat)
            super.onCreate(savedInstanceState)
        }
    }
}
