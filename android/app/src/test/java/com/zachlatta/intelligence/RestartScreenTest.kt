package com.zachlatta.intelligence

import android.Manifest
import android.app.Activity
import android.app.Application
import android.content.Intent
import android.net.Uri
import android.os.Looper
import android.view.View
import android.webkit.CookieManager
import android.webkit.RenderProcessGoneDetail
import android.webkit.WebResourceRequest
import android.webkit.WebResourceResponse
import android.webkit.WebView
import android.widget.TextView
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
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
import org.robolectric.shadows.ShadowLog
import java.time.Duration

/**
 * A page that cannot be loaded, in the app and in a bubble. Robolectric has no browser engine: the test says
 * what a WebView says of its loads. That a real one says so, and what becomes of its history, is seen on an emulator.
 */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
class RestartScreenTest {
    private val app: Application get() = RuntimeEnvironment.getApplication()
    private val server = "https://example.com"
    private val chat = "$server/bots/alpha"
    private val run = "$server/workflow-runs/00000000-0000-4000-8000-000000000001"

    @Before
    fun setUp() {
        shadowOf(app).grantPermissions(Manifest.permission.POST_NOTIFICATIONS, Manifest.permission.RECORD_AUDIO)
        AppPrefs(app).serverUrl = server
        ActiveConversationTracker.resetForTest()
        AlertRuntime::class.java.getDeclaredField("instance").apply { isAccessible = true }.set(null, null)
    }

    /** Does [act] in the app and in a bubble, each on a chat from which the person tapped a link to a run. */
    private fun inBothWindows(act: Window.() -> Unit) {
        val bubble = Intent(app, BubbleActivity::class.java).putExtra(BubbleActivity.EXTRA_TARGET_URL, chat)
        for (controller in listOf<ActivityController<out Activity>>(
            Robolectric.buildActivity(MainActivity::class.java).setup(),
            Robolectric.buildActivity(BubbleActivity::class.java, bubble).setup(),
        )) {
            Window(controller).apply {
                shadowOf(web).pushEntryToHistory(chat)
                opens(chat)
                shadowOf(web).pushEntryToHistory(run)
                act()
            }
            controller.pause().stop().destroy()
        }
    }

    private inner class Window(val controller: ActivityController<out Activity>) {
        val activity: Activity = controller.get()
        val name: String = activity.javaClass.simpleName
        val web: WebView get() = activity.findViewById(if (activity is MainActivity) R.id.main_webview else R.id.bubble_webview)
        val client get() = shadowOf(web).webViewClient!!
        val cover: View? get() = activity.findViewById(R.id.restart_screen)
        val tries get() = shadowOf(web).reloadInvocations
        var came = 0 // the last try that brought a page
        val configurator: WebViewConfigurator
            get() = activity.javaClass.getDeclaredField("configurator").apply { isAccessible = true }.get(activity) as WebViewConfigurator

        fun words(id: Int) = activity.findViewById<TextView>(id).text.toString()

        /** A page of the server comes. */
        fun opens(url: String) = ends(url)

        private fun ends(url: String) {
            if (web.url != url) shadowOf(web).pushEntryToHistory(url)
            client.doUpdateVisitedHistory(web, url, false)
            client.onPageCommitVisible(web, url)
            client.onPageFinished(web, url)
        }

        /** What a failure leaves in the WebView: its page, under its address. */
        fun leaves(url: String) = ends(url)

        /** The proxy answers for the server. */
        fun proxyAnswers(url: String = run, status: Int = 404, headers: Map<String, String> = emptyMap(), method: String = "GET", mainPage: Boolean = true) {
            saysFailed(url, status, headers, method, mainPage)
            if (mainPage) ends(url)
        }

        /** The word of a failure alone, as it comes for a load that another has replaced. */
        fun saysFailed(url: String = run, status: Int = 404, headers: Map<String, String> = emptyMap(), method: String = "GET", mainPage: Boolean = true) =
            client.onReceivedHttpError(web, request(url, method, mainPage), WebResourceResponse("text/plain", "utf-8", status, "Error", headers, null))

        val lastLoaded: String? get() = shadowOf(web).lastLoadedUrl

        fun nothingAnswers(url: String = run) {
            configurator.loadFailed(request(url), -6, "net::ERR_CONNECTION_REFUSED")
            client.onPageFinished(web, url)
        }

        /** What the page in the WebView is, and its age in ms if that matters: the answer to what it was asked last. */
        fun pageIs(what: String) = shadowOf(web).lastEvaluatedJavascriptCallback.onReceiveValue("\"$what\"")

        fun covered(what: String) = assertNotNull("$name: $what", cover)
        fun uncovered(what: String) = assertNull("$name: $what", cover)
        fun tried(times: Int, what: String) = assertEquals("$name: $what", times, tries)
    }

    private fun request(url: String, method: String = "GET", mainPage: Boolean = true, redirect: Boolean = false) = object : WebResourceRequest {
        override fun getUrl(): Uri = Uri.parse(url)
        override fun isForMainFrame() = mainPage
        override fun isRedirect() = redirect
        override fun hasGesture() = false
        override fun getMethod() = method
        override fun getRequestHeaders() = emptyMap<String, String>()
    }

    private fun passes(ms: Long) = shadowOf(Looper.getMainLooper()).idleFor(Duration.ofMillis(ms))

    @Test
    fun itCoversTheDeadPageAndOpensThePageWhenItComes() = inBothWindows {
        proxyAnswers()
        covered("a proxy's 404")
        assertEquals("Intelligence is restarting", words(R.id.restart_title))
        val first = cover
        passes(1_999)
        tried(0, "before 2 s")
        passes(1)
        tried(1, "after 2 s")
        proxyAnswers(status = 502)
        assertTrue("$name: the same cover, never gone", first === cover)
        passes(3_999)
        tried(1, "before 4 s more")
        passes(1)
        tried(2, "after 4 s more")
        covered("while it tries")
        opens(run)
        uncovered("once the page came")
        passes(300_000)
        tried(2, "after the page came")
    }

    @Test
    fun theFirstPageOfTheAppIsLoadedAgainToo() {
        val w = Window(Robolectric.buildActivity(MainActivity::class.java).setup())
        w.client.shouldOverrideUrlLoading(w.web, request("$server/workflows", redirect = true)) // as the server does for /
        w.saysFailed("$server/workflows")
        w.covered("the page that the first one led to")
        w.leaves("$server/workflows")
        passes(2_000)
        w.tried(1, "the first page")
    }

    @Test
    fun aRedirectThatTheWebViewDoesNotTellOfIsCoveredWhenItsPageComes() {
        val w = Window(Robolectric.buildActivity(MainActivity::class.java).setup())
        w.saysFailed("$server/workflows")
        w.uncovered("it could be about a load that was replaced")
        w.leaves("$server/workflows")
        w.covered("it was not")
        passes(2_000)
        w.tried(1, "the page")
    }

    @Test
    fun withNoAnswerItSaysNoConnection() = inBothWindows {
        nothingAnswers()
        assertEquals("No connection", words(R.id.restart_title))
        passes(2_000)
        tried(1, "with no connection")
        proxyAnswers()
        assertEquals("the server's proxy is there again", "Intelligence is restarting", words(R.id.restart_title))
    }

    @Test
    fun after2MinutesItIsForThePersonToTry() = inBothWindows {
        nothingAnswers()
        repeat(300) {
            val before = tries
            passes(1_000)
            if (tries != before) nothingAnswers()
        }
        tried(13, "in 2 minutes") // 3 in 14 s, then 10 more until 114 s
        assertEquals(activity.getString(R.string.restart_stopped), words(R.id.restart_text))
        activity.findViewById<View>(R.id.restart_try).performClick()
        tried(14, "on the button")
        nothingAnswers()
        passes(300_000)
        tried(14, "after the button")
        activity.findViewById<View>(R.id.restart_try).performClick()
        opens(run)
        uncovered("on the button")
    }

    @Test
    fun the2MinutesBeginWithTheFailure() = inBothWindows {
        opens(chat)
        passes(600_000) // reading
        shadowOf(web).pushEntryToHistory(run)
        proxyAnswers()
        passes(2_000)
        tried(1, "after a long read")
        opens(run)
        passes(600_000)
        proxyAnswers()
        passes(2_000)
        tried(2, "a second time")
    }

    @Test
    fun itTriesOnlyInFront() = inBothWindows {
        proxyAnswers()
        controller.pause()
        passes(300_000)
        tried(0, "paused")
        controller.resume()
        passes(2_000)
        tried(1, "in front again")
        controller.pause()
        proxyAnswers() // the answer comes while another app is in front
        passes(300_000)
        tried(1, "paused while it tried")
        controller.resume()
        passes(4_000)
        tried(2, "in front once more")
    }

    @Test
    fun backLeadsToTheChatAndEndsIt() = inBothWindows {
        proxyAnswers()
        activity.findViewById<View>(R.id.restart_back).performClick()
        assertEquals(name, 1, shadowOf(web).goBackInvocations)
        assertEquals(name, chat, web.url)
        covered("until the chat is there")
        opens(chat)
        pageIs("app")
        uncovered("in the chat")
        passes(300_000)
        tried(0, "after Back")
    }

    @Test
    fun goingElsewhereEndsIt() = inBothWindows {
        proxyAnswers()
        configurator.loadUrl("$server/workflows")
        passes(300_000)
        tried(0, "on the way elsewhere")
        opens("$server/workflows")
        uncovered("elsewhere")
    }

    @Test
    fun aLateFailureAfterBackIsNotAboutTheChat() = inBothWindows {
        proxyAnswers()
        passes(2_000)
        tried(1, "a try is under way")
        activity.findViewById<View>(R.id.restart_back).performClick()
        saysFailed()
        passes(14_000)
        tried(1, "after a late failure")
        opens(chat)
        pageIs("app")
        uncovered("in the chat")
        passes(300_000)
        tried(1, "in the chat")
    }

    @Test
    fun aLateFailureAfterANoticeIsNotAboutItsPageAndTheButtonAsksForThatPage() = inBothWindows {
        proxyAnswers()
        passes(2_000)
        configurator.loadUrl("$server/workflows")
        saysFailed()
        passes(14_000)
        tried(1, "after a late failure")
        shadowOf(web).pushEntryToHistory(run) // a real WebView is still at the page that failed
        web.loadUrl("about:blank") // so that the next load is seen
        activity.findViewById<View>(R.id.restart_try).performClick()
        assertEquals(name, "$server/workflows", lastLoaded)
        tried(1, "on the button")
        proxyAnswers("$server/workflows")
        passes(4_000) // the button was the first try
        tried(2, "the notice's own page")
        opens("$server/workflows")
        uncovered("at the notice's page")
    }

    /** The page at [url] takes the place of the one before it, and is still loading. */
    private fun Window.comes(url: String) {
        if (web.url != url) shadowOf(web).pushEntryToHistory(url)
        client.doUpdateVisitedHistory(web, url, false)
    }

    @Test
    fun aLateFailureWhileTheNextPageIsStillLoadingIsNotAboutThatPage() {
        val notice = "$server/workflows"
        for (way in listOf("Back", "a notice", "Try again after a notice")) inBothWindows {
            proxyAnswers()
            passes(2_000)
            tried(1, "a try is under way")
            val next = if (way == "Back") chat else notice
            if (way == "Back") activity.findViewById<View>(R.id.restart_back).performClick() else configurator.loadUrl(notice)
            if (way.startsWith("Try again")) activity.findViewById<View>(R.id.restart_try).performClick()
            val before = tries
            comes(next)
            saysFailed(run)
            passes(30_000)
            tried(before, "$way: nothing is asked for again")
            assertEquals("$name: $way: still at its own page", next, web.url)
            assertEquals("$name: $way", activity.getString(R.string.restart_waiting), words(R.id.restart_text))
            opens(next)
            if (way == "Back") pageIs("app")
            uncovered("$way: the page")
            passes(300_000)
            tried(before, "$way: at the page")
        }
    }

    @Test
    fun theFailureOfThePageThatIsStillLoadingCountsAndSoDoesThatOfItsForm() = inBothWindows {
        val page = "$server/workflows"
        val form = "$server/embed/form/example"
        configurator.loadUrl(page)
        comes(page)
        saysFailed(page)
        covered("its own failure")
        client.onPageFinished(web, page)
        passes(2_000)
        tried(1, "the page")

        opens(page)
        uncovered("the page")
        configurator.loadUrl(page)
        comes(page)
        saysFailed(form, method = "POST") // sent before the page had finished
        comes(form)
        covered("the form's failure, once its page comes")
        assertEquals(name, activity.getString(R.string.restart_sent), words(R.id.restart_text))
        passes(60_000)
        tried(1, "a form")

        configurator.loadUrl(page)
        opens(page)
        uncovered("the page once more")
        saysFailed(form, method = "POST")
        covered("the form's failure, at once when the page had finished")
    }

    @Test
    fun aHomePageThatFailedIsAskedForAgainAndNotLeftForTheBotsPage() = inBothWindows {
        CookieManager.getInstance().setCookie(server, "intelligence_session=example")
        val home = "$server/"
        web.loadUrl("about:blank") // so that the next load is seen
        proxyAnswers(home)
        covered("the home page")
        assertEquals("$name: it is not left", "about:blank", lastLoaded)
        passes(2_000)
        tried(1, "the home page")
        client.onPageFinished(web, home) // the end of the dead page, while the try is on its way
        assertEquals("$name: nor while it is asked for", "about:blank", lastLoaded)
        client.shouldOverrideUrlLoading(web, request("$server/workflows", redirect = true))
        opens("$server/workflows")
        uncovered("where the server sends it")
        assertEquals("$name: it stays there", "about:blank", lastLoaded)
        opens(home)
        val left = activity is MainActivity && BuildConfig.BOTS_ONLY
        assertEquals("$name: one that did load goes on as before", if (left) "$server/bots" else "about:blank", lastLoaded)
        CookieManager.getInstance().removeAllCookies(null)
    }

    @Test
    fun theAnswerToAFormIsNeverReloaded() = inBothWindows {
        val form = "$server/embed/form/example"
        opens(form)
        configurator.loadUrl(run)
        saysFailed(form, method = "POST")
        uncovered("a late word about the form")
        shadowOf(web).pushEntryToHistory(form) // the WebView is still there
        saysFailed(run)
        covered("the page after it")
        passes(2_000)
        tried(0, "the current history entry belongs to the form")
        assertEquals("$name: the page is asked for by its address", run, web.url)

        shadowOf(web).pushEntryToHistory(form) // nothing answers, so the WebView is still at the form
        passes(15_000)
        tried(0, "nor after a try that hung")
        assertEquals("$name: asked for by its address again", run, web.url)
    }

    @Test
    fun aNoticeForAnotherPlaceInThePageThatFailedAsksForThePage() = inBothWindows {
        proxyAnswers()
        configurator.loadUrl("$run#reply")
        client.doUpdateVisitedHistory(web, "$run#reply", false) // the WebView only moves within the dead page
        client.onPageFinished(web, "$run#reply")
        covered("still the dead page")
        passes(2_000)
        tried(1, "the page is asked for")
        opens("$run#reply")
        uncovered("once it came")
    }

    @Test
    fun aTryThatTheServerSendsElsewhereEndsThere() = inBothWindows {
        proxyAnswers()
        passes(2_000)
        client.shouldOverrideUrlLoading(web, request("$server/workflows", redirect = true))
        proxyAnswers("$server/workflows")
        covered("the page it was sent to failed too")
        passes(4_000)
        tried(2, "the page it was sent to")
        client.shouldOverrideUrlLoading(web, request("$server/login?next=%2Fworkflows", redirect = true))
        opens("$server/login?next=%2Fworkflows")
        uncovered("at the sign-in page")
        passes(300_000)
        tried(2, "at the sign-in page")
    }

    @Test
    fun aTryThatNothingAnswersDoesNotEndTheTrying() = inBothWindows {
        proxyAnswers()
        passes(2_000)
        tried(1, "the first, which hangs")
        passes(14_999)
        tried(1, "within its 15 s")
        passes(1)
        tried(2, "after 15 s")
        controller.pause()
        passes(300_000)
        tried(2, "paused")
        controller.resume()
        passes(30_000)
        tried(3, "after 30 s in front")
        passes(60_000)
        tried(4, "after 60 s")
        assertEquals(activity.getString(R.string.restart_waiting), words(R.id.restart_text))
        passes(13_000)
        assertEquals(activity.getString(R.string.restart_stopped), words(R.id.restart_text))
        passes(300_000)
        tried(4, "the last is not cut off")
        opens(run)
        uncovered("when it is answered after all")
    }

    @Test
    fun aPageThatHasBegunToComeIsNotCutOff() = inBothWindows {
        proxyAnswers()
        passes(2_000)
        passes(14_000)
        client.doUpdateVisitedHistory(web, run, true)
        passes(300_000)
        tried(1, "a slow page")
        opens(run)
        uncovered("the slow page")
    }

    // The WebView's word of a page that came is missed, late or taken for another's: the screen sees the page itself.

    @Test
    fun aPageOfWhichNothingButItsArrivalIsHeardTakesTheScreenAway() = inBothWindows {
        proxyAnswers()
        passes(2_000)
        client.doUpdateVisitedHistory(web, run, true)
        passes(2_000)
        covered("until the screen knows what is there")
        pageIs("page 100")
        uncovered("a loaded page")
        passes(300_000)
        tried(1, "at a loaded page")
    }

    @Test
    fun aPageOfWhichNothingAtAllIsHeardTakesTheScreenAway() = inBothWindows {
        proxyAnswers()
        passes(600_000)
        covered("the tries are used up")
        pageIs("page 9000")
        uncovered("a loaded page")
    }

    @Test
    fun aPageTakenForTheOneThatFailedTakesTheScreenAway() = inBothWindows {
        proxyAnswers()
        passes(2_000)
        proxyAnswers() // its failure, and then the arrival of a page that did not fail
        passes(2_000)
        pageIs("page 100")
        uncovered("a loaded page")
    }

    @Test
    fun aPageThatCameWhileAnotherAppWasInFrontTakesTheScreenAwayOnReturn() = inBothWindows {
        proxyAnswers()
        passes(2_000)
        controller.pause()
        client.doUpdateVisitedHistory(web, run, true)
        passes(300_000)
        controller.resume()
        pageIs("page 299000")
        uncovered("in front again")
    }

    @Test
    fun aFailureHeardOnlyAfterTheNextPageCameDoesNotHideIt() = inBothWindows {
        proxyAnswers()
        passes(1_000)
        configurator.loadUrl("$server/workflows")
        client.doUpdateVisitedHistory(web, "$server/workflows", false)
        saysFailed(run)
        passes(2_000) // the next look
        pageIs("page 100")
        uncovered("the next page")
        passes(300_000)
        tried(0, "the page that was left")
        assertEquals("$name: nor is it asked for by its address", "$server/workflows", web.url)
    }

    @Test
    fun theServersOwn404OfWhichOnlyItsArrivalIsHeardTakesTheScreenAway() = inBothWindows {
        proxyAnswers()
        passes(2_000)
        client.doUpdateVisitedHistory(web, run, true)
        passes(2_000)
        pageIs("error 100")
        uncovered("an error page that came without a failure")
    }

    /**
     * For [looks] looks, 2 seconds apart, the page is [what]: its kind, its age in ms, whether its answer is there to the
     * end, whether it has a body, how many of its files have finished, its elements, and whether all its scripts and
     * style sheets came. Each try brings the page anew.
     */
    private fun Window.sees(what: String, looks: Int) = repeat(looks) {
        passes(2_000)
        if (tries != came) {
            came = tries
            client.doUpdateVisitedHistory(web, web.url, true)
        }
        pageIs(what)
    }

    /** At which of [looks] looks at a page that stalls it was loaded, a first try after a failure included. */
    private fun Window.loadedAt(looks: Int) = (1..looks).filter {
        val before = tries
        sees(stalled, 1)
        tries != before
    }

    /** As it was seen in a WebView: tags of its head, no body, and its first script not there. */
    private val stalled = "loading 100 1 0 0 4 0"
    private val beginning = "loading 100 1 1 3 40 1"
    private fun logged() = ShadowLog.getLogsForTag(RestartScreen.TAG).map { it.msg }
    private fun Window.says(id: Int, what: String) = assertEquals("$name: $what", activity.getString(id), words(R.id.restart_text))

    @Test
    fun aStalledPageIsLoadedAgainAndTheLogSaysThatItCame() = inBothWindows {
        ShadowLog.clear()
        val address = "$run?find=words"
        proxyAnswers(address)
        sees(stalled, 5) // first seen after 2 s, so for 8 s now
        tried(1, "it may still begin")
        sees(stalled, 1)
        tried(2, "after 10 s")
        opens(address)
        uncovered("once it came")
        passes(300_000)
        tried(2, "at the page")
        assertEquals(
            "$name: only the outcome and counts, without the address or query",
            listOf("stalled page: loading it again, 1 of 3 (4 elements)", "stalled page: it came after 1 of 3"),
            logged(),
        )
    }

    @Test
    fun aPageThatStaysStalledKeepsTheScreenAndItsButtons() = inBothWindows {
        ShadowLog.clear()
        proxyAnswers()
        // The try after the failure; then 10, 20 and 40 s from the look that first saw the page of the load before.
        assertEquals(name, listOf(1, 6, 17, 38), loadedAt(38))
        says(R.string.restart_waiting, "the third load is on its way")
        assertEquals(name, emptyList<Int>(), loadedAt(1))
        says(R.string.restart_stopped, "no load is to come")
        assertEquals(name, emptyList<Int>(), loadedAt(200))
        says(R.string.restart_stopped, "for good")
        covered("there is nothing to show")
        assertTrue(activity.findViewById<View>(R.id.restart_try).isShown && activity.findViewById<View>(R.id.restart_back).isShown)
        assertEquals("$name: ${logged()}", 4, logged().size)
        assertEquals("stalled page: still stalled, given up after 3 of 3 (4 elements)", logged().last())
    }

    @Test
    fun aTapOnTryAgainBeginsTheWaitsAnew() {
        // in the wait of 10, 20 and 40 s, and after the end
        for (looks in listOf(3, 10, 25, 45)) inBothWindows {
            proxyAnswers()
            sees(stalled, looks)
            val before = tries
            activity.findViewById<View>(R.id.restart_try).performClick()
            tried(before + 1, "on the button, after $looks looks")
            sees(stalled, 1)
            says(R.string.restart_waiting, "a load is to come, after $looks looks")
            assertEquals("$name, after $looks looks", listOf(5, 16, 37), loadedAt(200)) // one look less: it is the one above
            says(R.string.restart_stopped, "at the end, after $looks looks")
        }
    }

    @Test
    fun aSlowFirstScriptThatComesIn10SecondsIsWaitedFor() = inBothWindows {
        ShadowLog.clear()
        proxyAnswers()
        sees(stalled, 5)
        says(R.string.restart_waiting, "it may still begin")
        sees("loading 100 1 0 1 9 0", 3)
        says(R.string.restart_waiting, "it has begun")
        sees("loading 100 1 0 1 9 0", 100)
        says(R.string.restart_stopped, "it does not open, and is not loaded again")
        opens(run)
        uncovered("the page")
        tried(1, "a slow script")
        assertEquals(emptyList<String>(), logged())
    }

    @Test
    fun aSlowerFirstScriptCostsOneLoad() = inBothWindows {
        proxyAnswers()
        sees(stalled, 6)
        tried(2, "after 10 s")
        sees(stalled, 4)
        sees(beginning, 1)
        says(R.string.restart_waiting, "it has begun")
        opens(run)
        uncovered("the page")
        passes(300_000)
        tried(2, "one load")
    }

    @Test
    fun aLoadAgainThatFailsOrHangsHasTheUsualWaitsAndNoOther() = inBothWindows {
        proxyAnswers()
        sees(stalled, 6)
        tried(2, "loaded again")
        proxyAnswers()
        passes(7_999)
        tried(2, "8 s after a failure")
        passes(1)
        tried(3, "the third wait of the tries")
        passes(14_999)
        tried(3, "it hangs")
        passes(1)
        tried(4, "after 15 s")
    }

    /** The page stalled and is loaded again; that load is on its way when the first page begins after all. */
    private fun Window.beginsLate() {
        ShadowLog.clear()
        proxyAnswers()
        sees(stalled, 6)
        tried(2, "loaded again")
        passes(2_000)
        pageIs("loading 12000 1 1 3 40 1") // it came 10 s before it was loaded again
    }

    @Test
    fun aPageThatBeginsWhileItIsLoadedAgainEndsTheLoading() = inBothWindows {
        beginsLate()
        controller.pause()
        controller.resume()
        passes(300_000)
        tried(2, "no third load")
        covered("until it is loaded")
        pageIs("page 312000 1 1 9 90 1")
        uncovered("the first page")
        passes(300_000)
        tried(2, "at the page")
    }

    @Test
    fun theWordsAreRightWhenThatLoadHangsAndWhenItsPageComes() = inBothWindows {
        beginsLate()
        says(R.string.restart_stopped, "nothing more is tried")
        passes(60_000)
        pageIs("loading 72000 1 1 3 40 1")
        says(R.string.restart_stopped, "still")
        client.doUpdateVisitedHistory(web, web.url, true)
        passes(2_000)
        pageIs(beginning)
        says(R.string.restart_waiting, "the second page came and is being loaded")
        opens(web.url!!)
        uncovered("the second page")
        tried(2, "no third load")
    }

    @Test
    fun theWordsAreRightWhenTheSecondPageStallsToo() = inBothWindows {
        beginsLate()
        sees(stalled, 1) // the second page comes
        says(R.string.restart_stopped, "it is not loaded again")
        assertEquals(name, "stalled page: still stalled, given up after 1 of 3 (4 elements)", logged().last())
        sees(stalled, 100)
        tried(2, "no third load")
        says(R.string.restart_stopped, "for good")
        sees(beginning, 1)
        says(R.string.restart_waiting, "it begins after all")
        pageIs("page 100 1 1 9 90 1")
        uncovered("the second page")
    }

    @Test
    fun aSlowPageIsNotLoadedAgain() {
        // its answer is not there to the end; the static Bots page, whose script never runs
        for (slow in listOf("loading 100 0 0 0 4 0", "starting 100 1 1 0 9 0")) inBothWindows {
            ShadowLog.clear()
            proxyAnswers()
            sees(slow, 5)
            says(R.string.restart_waiting, "for 8 s, $slow")
            sees(slow, 100)
            says(R.string.restart_stopped, "it does not open, $slow")
            sees(beginning, 100) // it waits for a file
            tried(1, "a slow page, $slow")
            assertEquals(emptyList<String>(), logged())
        }
    }

    /** A page came 2 s after the failure and stalls. It is loaded again: by itself, or 4 s after it came by a tap. */
    private fun Window.loadsAgain(byTap: Boolean) {
        ShadowLog.clear()
        proxyAnswers()
        sees(stalled, if (byTap) 3 else 6)
        if (byTap) activity.findViewById<View>(R.id.restart_try).performClick()
        tried(2, "loaded again, by a tap: $byTap")
    }

    @Test
    fun theOldPageThatOurLoadCutOffDoesNotPassForOneThatCame() {
        for (byTap in listOf(false, true)) inBothWindows {
            loadsAgain(byTap)
            val age = if (byTap) 4_000 else 10_000
            passes(2_000)
            pageIs("page ${age + 2_000} 1 1 9 90 0")
            covered("the old page, complete, without its first script, by a tap: $byTap")
            passes(2_000)
            pageIs("loading ${age + 4_000} 1 1 9 90 0")
            covered("the old page, half done")
            says(R.string.restart_waiting, "a load is on its way")
            assertTrue("$name: ${logged()}", logged().none { "came" in it })
            passes(10_999)
            tried(2, "within the 15 s of that load")
            passes(1)
            tried(3, "after 15 s")
            sees(stalled, if (byTap) 5 else 10) // the wait of 10 s after a tap, else the second one, of 20
            tried(3, "the page that then came may still begin")
            sees(stalled, 1)
            tried(4, "the loads go on")
        }
    }

    @Test
    fun anOldPageWithAllItsFilesAndANewOneUnheardOfTakeTheScreenAway() {
        for (byTap in listOf(false, true)) for (there in listOf("page ${if (byTap) 6_000 else 12_000} 1 1 9 90 1", "page 1500 1 1 9 90 0")) inBothWindows {
            loadsAgain(byTap)
            passes(2_000)
            pageIs(there)
            uncovered("$there, by a tap: $byTap")
            passes(300_000)
            tried(2, "at the page")
        }
    }

    @Test
    fun aFormsAnswerThatStallsIsNotLoadedAgain() = inBothWindows {
        ShadowLog.clear()
        proxyAnswers(method = "POST")
        client.doUpdateVisitedHistory(web, web.url, false)
        sees(stalled, 100)
        tried(0, "a form")
        assertEquals(emptyList<String>(), logged())
    }

    @Test
    fun aStalledPageHasItsWaitAgainAfterAReturn() = inBothWindows {
        proxyAnswers()
        sees(stalled, 6 + 7)
        tried(2, "12 s into the wait of 20")
        controller.pause()
        passes(300_000)
        controller.resume()
        pageIs(stalled)
        says(R.string.restart_waiting, "just in front again")
        sees(stalled, 9)
        tried(2, "18 s in front")
        sees(stalled, 1)
        tried(3, "20 s in front")
    }

    @Test
    fun aFileThatComesIsNotAStalledPage() = inBothWindows {
        ShadowLog.clear()
        proxyAnswers()
        passes(2_000)
        tried(1, "its load is under way")
        shadowOf(web).downloadListener.onDownloadStart("https://example.org/example.bin", "", "", "application/octet-stream", 1)
        repeat(8) { // no page arrives with a file, whatever is there
            passes(2_000)
            pageIs(stalled)
        }
        covered("until the page before is there")
        tried(1, "a file")
        assertEquals("$name: gone back once, and not again for a stall", 1, shadowOf(web).goBackInvocations)
        assertEquals(emptyList<String>(), logged())
    }

    @Test
    fun aDeadPageKeepsTheScreen() = inBothWindows {
        for (method in listOf("GET", "POST")) {
            proxyAnswers(method = method)
            // a proxy's or the WebView's error page; the plain offline page; one on its way; the page before; no answer
            for (what in listOf("error 100", "offline 100", "starting 100", "loading 100", "page 5000000", "app 5000000", "page", "null")) {
                passes(2_000)
                pageIs(what)
                covered("$method, $what")
            }
        }
    }

    @Test
    fun aWayBackThatNothingAnswersIsGoneOnceMore() = inBothWindows {
        shadowOf(web).setCanGoBack(true)
        proxyAnswers()
        activity.findViewById<View>(R.id.restart_back).performClick()
        passes(15_000)
        assertEquals(name, 2, shadowOf(web).goBackInvocations)
        tried(0, "no reload of the page that was left")
    }

    @Test
    fun aWayBackThatNothingAnswersWaitsWhileAnotherAppIsInFront() = inBothWindows {
        shadowOf(web).setCanGoBack(true)
        proxyAnswers()
        activity.findViewById<View>(R.id.restart_back).performClick()
        controller.pause()
        passes(300_000)
        assertEquals("$name: paused", 1, shadowOf(web).goBackInvocations)
        controller.resume()
        passes(15_000)
        assertEquals("$name: in front again", 2, shadowOf(web).goBackInvocations)
    }

    @Test
    fun anotherServerInSettingsEndsTheTriesOfTheOldOne() {
        for (paused in listOf(false, true)) {
            AppPrefs(app).serverUrl = server
            inBothWindows {
                val other = "https://other.example.com"
                AppPrefs(app).serverUrl = server
                proxyAnswers()
                if (paused) controller.pause()
                AppPrefs(app).serverUrl = other
                if (paused) controller.resume() else passes(2_000)
                tried(0, "the old server")
                val start = if (activity is BubbleActivity) "/bots" else BuildConfig.START_PATH
                assertEquals("$name, paused $paused", other + start, lastLoaded)
                AppPrefs(app).serverUrl = server
            }
        }
    }

    @Test
    fun aRendererThatDiesAndAWindowThatClosesEndIt() = inBothWindows {
        proxyAnswers()
        val old = web
        client.onRenderProcessGone(web, object : RenderProcessGoneDetail() {
            override fun didCrash() = true
            override fun rendererPriorityAtExit() = 0
        })
        passes(300_000)
        uncovered("with a new WebView")
        assertEquals(name, 0, shadowOf(old).reloadInvocations)
        tried(0, "with a new WebView")
        proxyAnswers()
        covered("the new WebView's page")
        closing = web
    }.also {
        passes(300_000)
        assertEquals("closed", 0, shadowOf(closing).reloadInvocations)
    }

    private var closing: WebView? = null

    @Test
    fun theServersOwnAnswersPartsOfAPageOtherSitesAndSignInAreLeft() = inBothWindows {
        proxyAnswers(headers = mapOf("x-intelligence-app" to "1"))
        uncovered("the server's own 404")
        proxyAnswers("$server/icon.svg", mainPage = false)
        uncovered("a picture")
        proxyAnswers("https://example.org/")
        uncovered("another site")
        proxyAnswers("$server/login?next=%2Fworkflows")
        uncovered("the sign-in page")
        configurator.loadFailed(request(run), -1, "net::ERR_ABORTED")
        uncovered("a load that was replaced")
        passes(300_000)
        tried(0, "none of them")
    }

    @Test
    fun aFormIsNeverSentAgain() = inBothWindows {
        proxyAnswers(method = "POST")
        covered("a form")
        assertEquals(activity.getString(R.string.restart_sent), words(R.id.restart_text))
        passes(300_000)
        controller.pause().resume()
        passes(300_000)
        tried(0, "by itself")
        activity.findViewById<View>(R.id.restart_try).performClick()
        tried(0, "on the button")
        assertEquals("$name: back to the page", 1, shadowOf(web).goBackInvocations)
    }

    @Test
    fun aBotsPageFromThePhonesOwnCopyIsNotCovered() = inBothWindows {
        proxyAnswers(chat) // the browser asks the server too, whatever sw.js then shows
        uncovered("before it is known what is shown")
        pageIs("app")
        uncovered("the phone's own copy")
        passes(300_000)
        tried(0, "the phone's own copy")
    }

    @Test
    fun aBotsPageWithNoCopyIsCovered() = inBothWindows {
        proxyAnswers(chat)
        pageIs("other")
        covered("the proxy's page")
        passes(2_000)
        tried(1, "a Bots page")
        client.doUpdateVisitedHistory(web, chat, true)
        client.onPageCommitVisible(web, chat)
        pageIs("starting")
        covered("the static page before it says what it has")
        client.onPageFinished(web, chat)
        pageIs("offline")
        covered("the static page with nothing saved")
        passes(4_000)
        tried(2, "the static page with nothing saved")
        opens(chat)
        covered("until it is known what is shown")
        pageIs("app")
        uncovered("the app")

        opens(chat)
        pageIs("offline") // sw.js' own words, of which the WebView may say nothing
        assertEquals("No connection", words(R.id.restart_title))
    }

    /** The static Bots page with nothing saved, which asks for itself anew once the server answers it. */
    private fun Window.staticPage() {
        client.doUpdateVisitedHistory(web, chat, true)
        client.onPageCommitVisible(web, chat)
        client.onPageFinished(web, chat)
        pageIs("offline")
    }

    @Test
    fun aBotsPageThatGoesOnByItselfTakesTheCoverAway() {
        for (there in listOf(chat, "$server/login?next=%2Fbots")) {
            inBothWindows {
                opens(chat)
                pageIs("offline")
                covered("nothing saved")
                repeat(130) {
                    val before = tries
                    passes(1_000)
                    if (tries != before) staticPage()
                }
                val used = tries
                passes(60_000)
                tried(used, "the tries are used up")
                opens(there)
                if (there == chat) pageIs("app")
                uncovered("the page went on to $there")
            }
        }
    }

    @Test
    fun aBotsPageThatFailsAgainByItselfNeitherStartsAnewNorFlashes() = inBothWindows {
        saysFailed(chat)
        staticPage()
        val first = cover
        covered("nothing saved")
        repeat(65) { // its own reloads, two seconds apart, of which the WebView tells or not
            passes(2_000)
            if (it % 2 == 0) saysFailed(chat)
            staticPage()
            assertTrue("$name: the same cover", first === cover)
        }
        val used = tries
        assertEquals(activity.getString(R.string.restart_stopped), words(R.id.restart_text))
        passes(300_000)
        tried(used, "after 2 minutes")
    }

    @Test
    fun thePageBelowIsOutOfReachWhileItIsCovered() = inBothWindows {
        proxyAnswers()
        assertEquals(View.IMPORTANT_FOR_ACCESSIBILITY_NO_HIDE_DESCENDANTS, web.importantForAccessibility)
        assertFalse(web.isFocusable)
        assertTrue("touches stay on the cover", cover!!.isClickable)
        passes(2_000)
        opens(run)
        assertEquals(View.IMPORTANT_FOR_ACCESSIBILITY_AUTO, web.importantForAccessibility)
        assertTrue(web.isFocusable)
    }
}
