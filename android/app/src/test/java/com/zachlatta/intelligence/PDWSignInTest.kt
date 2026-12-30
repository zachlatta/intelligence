package com.zachlatta.intelligence

import android.Manifest
import android.app.Activity
import android.app.Application
import android.content.Intent
import android.net.Uri
import android.webkit.WebResourceRequest
import android.webkit.WebView
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.android.controller.ActivityController
import org.robolectric.annotation.Config

/** PDW's sign-in page is the one page of another site that stays in the app, in both its windows. */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
class PDWSignInTest {
    private val server = "https://intelligence.example.com"
    private val pdw = "https://pdw.example.com"
    private val signIn = "$pdw/oauth/authorize?client_id=pdw-review-page&redirect_uri=https%3A%2F%2Fintelligence.example.com%2Fapp-signin%2Fpdw&state=x"

    @Test
    fun onlyTheExactSignInPageOfTheWholeWindowStays() {
        assertTrue(PDWSignIn.staysHere(pdw, signIn, true))
        assertTrue(PDWSignIn.staysHere(pdw, "$pdw/oauth/authorize", true))
        assertTrue(PDWSignIn.staysHere("$pdw:8443", "$pdw:8443/oauth/authorize?x=1", true))
        assertFalse("a frame", PDWSignIn.staysHere(pdw, signIn, false))
        assertFalse("before the server's page has named it", PDWSignIn.staysHere(null, signIn, true))
        for (other in listOf(
            "http://pdw.example.com/oauth/authorize", "$pdw/", "$pdw", "$pdw/oauth/authorize/", "$pdw/oauth/authorize/x", "$pdw/oauth/authorized",
            "$pdw/oauth/authorize#x", "$pdw/oauth/authorize;x", "$pdw/OAuth/authorize", "$pdw/oauth/token", "$pdw//oauth/authorize", "$pdw/x/../oauth/authorize",
            "$pdw/oauth%2Fauthorize", "$pdw/oauth/authoriz%65", "$pdw:8443/oauth/authorize", "$pdw:443/oauth/authorize", "$pdw./oauth/authorize",
            "https://pdw.example.com.evil.example/oauth/authorize", "https://evil.example/oauth/authorize", "https://xpdw.example.com/oauth/authorize",
            "https://someone" + "@pdw.example.com/oauth/authorize", "https://pdw.example.com" + "@evil.example/oauth/authorize", "https://pdw.example.com\\@evil.example/oauth/authorize",
            " $signIn", "javascript:alert(1)", "intent://pdw.example.com/oauth/authorize", "",
        )) {
            assertFalse(other, PDWSignIn.staysHere(pdw, other, true))
        }
    }

    @Test
    fun onlyTheServersOwnMainPageNamesTheSite() {
        assertEquals(pdw, PDWSignIn.originFrom(server, server, true, pdw))
        assertEquals("$pdw:8443", PDWSignIn.originFrom(server, server, true, "$pdw:8443"))
        assertNull("a frame", PDWSignIn.originFrom(server, server, false, pdw))
        for (source in listOf(null, "null", "", "https://evil.example", "http://intelligence.example.com")) assertNull("$source", PDWSignIn.originFrom(server, source, true, pdw))
        assertNull("no server is set", PDWSignIn.originFrom("", server, true, pdw))
        for (bad in listOf(
            null, "", "http://pdw.example.com", "$pdw/", "$pdw/oauth", "$pdw:443", "https://PDW.example.com", "https://someone" + "@pdw.example.com", "https://*.example.com",
            "https://", "$pdw\n", "$pdw ", "$pdw?x", "$pdw#x", server, "javascript:alert(1)",
        )) {
            assertNull("$bad", PDWSignIn.originFrom(server, server, true, bad))
        }
    }

    private val app: Application get() = RuntimeEnvironment.getApplication()

    private fun request(url: String, mainPage: Boolean = true, redirect: Boolean = false) = object : WebResourceRequest {
        override fun getUrl(): Uri = Uri.parse(url)
        override fun isForMainFrame() = mainPage
        override fun isRedirect() = redirect
        override fun hasGesture() = false
        override fun getMethod() = "GET"
        override fun getRequestHeaders() = emptyMap<String, String>()
    }

    @Test
    fun bothWindowsKeepTheSignInAndSendEveryOtherSiteToTheBrowser() {
        shadowOf(app).grantPermissions(Manifest.permission.POST_NOTIFICATIONS, Manifest.permission.RECORD_AUDIO)
        AppPrefs(app).serverUrl = server
        AlertRuntime::class.java.getDeclaredField("instance").apply { isAccessible = true }.set(null, null)
        val bubble = Intent(app, BubbleActivity::class.java).putExtra(BubbleActivity.EXTRA_TARGET_URL, "$server/bots/alpha")
        for (controller in listOf<ActivityController<out Activity>>(
            Robolectric.buildActivity(MainActivity::class.java).setup(),
            Robolectric.buildActivity(BubbleActivity::class.java, bubble).setup(),
        )) {
            val activity = controller.get()
            val name = activity.javaClass.simpleName
            val web = activity.findViewById<WebView>(if (activity is MainActivity) R.id.main_webview else R.id.bubble_webview)
            val configurator = activity.javaClass.getDeclaredField("configurator").apply { isAccessible = true }.get(activity) as WebViewConfigurator
            val client = shadowOf(web).webViewClient!!
            fun leaves(url: String, mainPage: Boolean = true, redirect: Boolean = false): Boolean {
                while (shadowOf(activity).nextStartedActivity != null) Unit
                val left = client.shouldOverrideUrlLoading(web, request(url, mainPage, redirect))
                val opened = shadowOf(activity).nextStartedActivity
                assertEquals("$name: $url opens the browser", left, opened?.action == Intent.ACTION_VIEW && opened.data.toString() == url)
                return left
            }
            assertTrue("$name: nobody has named PDW yet", leaves(signIn))
            assertEquals("$name: another site names itself", "", configurator.receiveSignIn("https://evil.example", "https://evil.example", true))
            assertTrue(name, leaves("https://evil.example/oauth/authorize"))
            assertEquals(name, pdw, configurator.receiveSignIn(pdw, server, true))
            assertFalse("$name: the sign-in stays", leaves(signIn))
            assertFalse("$name: the way back stays", leaves("$server/app-signin/pdw?code=c&state=x", redirect = true))
            assertTrue("$name: a frame's", leaves(signIn, mainPage = false))
            for (other in listOf("$pdw/mutation-review/requests/req_1", "$pdw/", "https://example.com/oauth/authorize", "https://pdw.example.com.evil.example/oauth/authorize")) {
                assertTrue("$name: $other", leaves(other))
                assertTrue("$name: a redirect to $other", leaves(other, redirect = true))
            }
            AppPrefs(app).serverUrl = "https://other.example.com"
            assertTrue("$name: another server is set, whose page has named nobody", leaves(signIn))
            assertEquals("$name: the server before may not name one now", "", configurator.receiveSignIn(pdw, server, true))
            assertTrue(name, leaves(signIn))
            assertEquals(name, pdw, configurator.receiveSignIn(pdw, "https://other.example.com", true))
            assertFalse("$name: the new server's page has", leaves(signIn))
            AppPrefs(app).serverUrl = server
            controller.pause().stop().destroy()
        }
    }
}
