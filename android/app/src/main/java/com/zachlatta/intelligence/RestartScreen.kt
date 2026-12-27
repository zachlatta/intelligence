package com.zachlatta.intelligence

import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import android.view.LayoutInflater
import android.view.View
import android.view.ViewGroup
import android.view.inputmethod.InputMethodManager
import android.webkit.WebView
import android.widget.Button
import android.widget.TextView
import androidx.appcompat.app.AppCompatActivity
import androidx.core.view.ViewCompat
import androidx.lifecycle.DefaultLifecycleObserver
import androidx.lifecycle.LifecycleOwner

/**
 * Covers [webView] while its page cannot be loaded because the server restarts or nothing answers, and tries
 * the page again. [RestartPolicy] decides which failures count and when to try.
 *
 * Reload the failed history entry when possible so Back still leads to the previous page. Keep the screen
 * in place between tries to avoid flashing the error page. [lookBelow] checks for a usable page in case
 * the WebView misses a callback.
 */
class RestartScreen(
    private val activity: AppCompatActivity,
    private val webView: WebView,
    private val server: () -> String,
    /** Goes to the page before, as Android's Back does. */
    private val goBack: () -> Unit,
    /** Opens the page the app starts with. */
    private val openStart: () -> Unit,
) : DefaultLifecycleObserver {
    private val handler = Handler(Looper.getMainLooper())
    private var cover: View? = null

    /** When the screen came, by the phone's uptime. */
    private var coverSince = 0L
    private val watch = Runnable { lookBelow() }

    /** The next try, or the end of the time that the one under way has. */
    private var nextTry: Runnable? = null

    /** What went wrong with the page last asked for, if it did. */
    private var trouble: RestartPolicy.Trouble? = null

    /** The page last asked for, and where its failure came to be in the history, once it did. */
    private var address = ""
    private var failedEntry = ""
    private var repeats = true

    /**
     * Until the requested page finishes, only failures along its redirect chain count. Otherwise a late
     * failure could take us back to a page we left. An empty set accepts any failure, as for a link.
     */
    private var awaited = emptySet<String>()

    /**
     * Count this failure only if its address enters the history. It could be an unreported redirect,
     * a form submitted while the page was loading, or a fragment change on the failed page.
     */
    private var passedOver: Pair<RestartPolicy.Trouble, RestartPolicy.Request>? = null

    /** How the page last asked for is asked for again while the WebView has not come to it; then by a reload. */
    private var askAgain: (() -> Unit)? = null

    /** Whether the page last asked for took the place of the one before it. */
    private var arrived = false

    /** Counts what the WebView was asked to load, so that an answer about an older page is not used. */
    private var load = 0

    private var tries = 0
    private var unanswered = 0
    private var inFront = false
    private var frontMs = 0L
    private var frontSince = 0L

    init {
        activity.lifecycle.addObserver(this)
    }

    private val isShown: Boolean get() = cover != null

    /** Whether the page in the WebView is one that failed, or the one before a page that is on its way. */
    val pageIsAway: Boolean get() = trouble != null || (isShown && !arrived)

    override fun onResume(owner: LifecycleOwner) {
        inFront = true
        frontSince = SystemClock.uptimeMillis()
        if (!isShown || movedServer()) return
        lookBelow()
        if (trouble != null) scheduleTry() else limitTry()
    }

    override fun onPause(owner: LifecycleOwner) {
        frontMs = frontSoFar()
        inFront = false
        cancelTry()
        handler.removeCallbacks(watch)
    }

    /** Ends it for good, with its WebView. */
    fun detach() {
        activity.lifecycle.removeObserver(this)
        asked()
        uncover()
    }

    private fun frontSoFar() = frontMs + if (inFront) SystemClock.uptimeMillis() - frontSince else 0

    // What the WebView is told to do, and tells.

    /**
     * The WebView is sent to [url], and by [again] once more if nothing answers. The screen, if shown, stays
     * until that page is there, and is from now on about that page.
     */
    fun leaving(url: String, again: () -> Unit) {
        val was = trouble
        startOver()
        asked()
        address = url
        repeats = true
        awaited = setOf(url)
        askAgain = again
        if (isShown) {
            if ('#' in url && RestartPolicy.samePage(url, webView.url.orEmpty())) {
                passedOver = (was ?: RestartPolicy.Trouble.RESTARTING) to RestartPolicy.Request(url, mainPage = true, method = "GET")
            }
            limitTry()
        }
        sayWhatHappens()
    }

    /** The page itself goes to [url], by a link, a script or, if [redirected], the server's answer. */
    fun pageGoesTo(url: String, redirected: Boolean) {
        passedOver = null
        awaited = if (redirected && awaited.isNotEmpty()) awaited + url else emptySet()
    }

    /** The page asked for by [request] failed with [found]. */
    fun failed(found: RestartPolicy.Trouble, request: RestartPolicy.Request) {
        if (awaited.isNotEmpty() && awaited.none { RestartPolicy.samePage(it, request.url) }) {
            passedOver = found to request
            return
        }
        cancelTry()
        trouble = found
        address = request.url
        failedEntry = ""
        awaited = emptySet()
        askAgain = null
        repeats = RestartPolicy.repeats(request.method)
        // The phone's own copy may have come in its place: finished() looks.
        if (isShown || !RestartPolicy.isBots(server(), request.url)) show()
    }

    /** The page at [url] took the place of the one before it. */
    fun arrived(url: String) {
        arrived = true
        if (awaited.isNotEmpty()) awaited += url
        askAgain = null
        passedOver?.let { (found, request) ->
            passedOver = null
            if (RestartPolicy.samePage(request.url, url)) failed(found, request)
        }
        if (trouble != null && failedEntry.isEmpty()) {
            failedEntry = url
        } else {
            trouble = null // the page that failed went on by itself, to one that did not
            cancelTry()
        }
    }

    /** The page at [url] can be seen. */
    fun visible(url: String?) {
        if (!isShown || !arrived || movedServer()) return
        if (RestartPolicy.isBots(server(), url)) {
            look { if (it == PAGE_APP) settle() }
        } else if (trouble == null) {
            settle()
        }
    }

    /** The page at [url] has loaded, or its load ended. */
    fun finished(url: String?) {
        if (arrived && url != null && awaited.any { RestartPolicy.samePage(it, url) }) awaited = emptySet()
        if (isShown && movedServer()) return
        if (RestartPolicy.isBots(server(), url)) {
            look { page ->
                when {
                    isShown && !arrived && trouble == null -> Unit // the end of a load that a newer one replaced
                    page == PAGE_APP || page == PAGE_STARTING -> settle()
                    trouble != null -> show()
                    page == PAGE_OFFLINE -> {
                        trouble = RestartPolicy.Trouble.NO_CONNECTION
                        address = url.orEmpty()
                        failedEntry = address
                        repeats = true
                        show()
                    }
                    else -> settle()
                }
            }
        } else if (!isShown) {
            trouble = null // of a Bots page that was left before it was looked at
        } else if (trouble == null && arrived) {
            settle()
        }
    }

    /** What was asked for came as a file, so no page takes the place of the one below. */
    fun becameDownload() {
        awaited = emptySet()
        if (!isShown || trouble != null) return
        if (webView.canGoBack()) goBack() else settle()
    }

    /** What the Bots page now in the WebView is: one of the PAGE_ values. */
    private fun look(then: (String) -> Unit) {
        val asked = load
        webView.evaluateJavascript(LOOK) { answer -> if (asked == load) then(kindOf(answer)) }
    }

    /**
     * Lets the screen go if the document in the WebView is a real page of the server, whatever the WebView told
     * of it or did not; and looks again soon. The document must be younger than the screen: until a page that
     * failed takes its place, the one before it is still there.
     */
    private fun lookBelow() {
        handler.removeCallbacks(watch)
        if (!isShown || !inFront) return
        handler.postDelayed(watch, RestartPolicy.LOOK_EVERY_MS)
        val since = coverSince
        val covered = SystemClock.uptimeMillis() - since
        webView.evaluateJavascript(LOOK) { answer ->
            val age = answer.orEmpty().trim('"').substringAfter(' ', "").toLongOrNull()
            if (!isShown || coverSince != since || age == null || age >= covered) return@evaluateJavascript
            if (!RestartPolicy.isOn(server(), webView.url.orEmpty())) return@evaluateJavascript
            when (kindOf(answer)) {
                PAGE_APP, PAGE_LOADED -> settle()
                // The page says it is a 404 or 5xx, but not whose. It is the server's own if it came without a failure.
                PAGE_ERROR -> if (arrived && trouble == null) settle()
            }
        }
    }

    private fun kindOf(answer: String?) = answer.orEmpty().trim('"').substringBefore(' ')

    private fun asked() {
        load++
        trouble = null
        passedOver = null
        arrived = false
    }

    private fun settle() {
        trouble = null
        uncover()
        startOver()
    }

    private fun startOver() {
        cancelTry()
        tries = 0
        unanswered = 0
        frontMs = 0
        frontSince = SystemClock.uptimeMillis()
    }

    // Trying again.

    private fun scheduleTry() {
        if (!inFront || !repeats || nextTry != null) return
        val wait = RestartPolicy.waitMs(tries, frontSoFar()) ?: return
        nextTry = Runnable { tryAgain() }.also { handler.postDelayed(it, wait) }
    }

    /** Ends the time of the try under way, so that one that nothing answers does not end the trying. */
    private fun limitTry() {
        if (!inFront || arrived || nextTry != null) return
        val left = RestartPolicy.TRY_FOR_MS - frontSoFar()
        if (left <= 0) return
        val limit = RestartPolicy.tryLimitMs(unanswered, frontSoFar())
        nextTry = if (limit != null) {
            Runnable {
                unanswered++
                tryAgain()
            }.also { handler.postDelayed(it, limit) }
        } else {
            // The last try may still be answered. When the 2 minutes are over, the words say that it is late.
            Runnable {
                nextTry = null
                sayWhatHappens()
            }.also { handler.postDelayed(it, left) }
        }
    }

    private fun cancelTry() {
        nextTry?.let(handler::removeCallbacks)
        nextTry = null
    }

    private fun tryAgain() {
        cancelTry()
        if (movedServer()) return
        tries++
        val again = askAgain
        val here = webView.url.orEmpty()
        asked()
        if (again != null) {
            again()
        } else if (here.isNotEmpty() && listOf(address, failedEntry).any { it.isNotEmpty() && RestartPolicy.samePage(it, here) }) {
            // The entry in the history is where a redirect led, if there was one.
            awaited = setOf(here, address)
            webView.reload()
        } else {
            // The current entry could belong to a different page, even a form submission.
            val page = address
            awaited = setOf(page)
            askAgain = { webView.loadUrl(page) }
            webView.loadUrl(page)
        }
        limitTry()
        sayWhatHappens()
    }

    /**
     * Whether the server was changed in Settings since the page was asked for. Then that page is not asked for
     * again: the start page of the server there is now takes its place.
     */
    private fun movedServer(): Boolean {
        if (RestartPolicy.isOn(server(), address)) return false
        cancelTry()
        if (server().isNotBlank()) openStart()
        return true
    }

    private fun pressed() {
        if (movedServer()) return
        when {
            repeats || trouble == null -> tryAgain()
            webView.canGoBack() -> goBack()
            else -> openStart()
        }
    }

    // The screen.

    private fun show() {
        val found = trouble ?: return
        val view = cover ?: addCover() ?: return
        scheduleTry()
        val title = if (found == RestartPolicy.Trouble.RESTARTING) R.string.restart_title else R.string.restart_no_connection
        view.findViewById<TextView>(R.id.restart_title).say(title)
        ViewCompat.setAccessibilityPaneTitle(view, activity.getString(title))
        sayWhatHappens()
        lookBelow()
    }

    private fun sayWhatHappens() {
        val text = when {
            !repeats -> R.string.restart_sent
            nextTry != null || !inFront -> R.string.restart_waiting
            else -> R.string.restart_stopped
        }
        cover?.findViewById<TextView>(R.id.restart_text)?.say(text)
    }

    /** Sets the words only if they are new, so that a screen reader does not say them at each try. */
    private fun TextView.say(id: Int) {
        val words = activity.getString(id)
        if (text.toString() != words) text = words
    }

    private fun addCover(): View? {
        val host = webView.parent as? ViewGroup ?: return null
        val view = LayoutInflater.from(activity).inflate(R.layout.restart_screen, host, false)
        view.findViewById<Button>(R.id.restart_try).setOnClickListener { pressed() }
        view.findViewById<Button>(R.id.restart_back).setOnClickListener { goBack() }
        activity.getSystemService(InputMethodManager::class.java)?.hideSoftInputFromWindow(webView.windowToken, 0)
        // Neither a screen reader nor a keyboard gets to the page below.
        webView.importantForAccessibility = View.IMPORTANT_FOR_ACCESSIBILITY_NO_HIDE_DESCENDANTS
        webView.isFocusable = false
        host.addView(view)
        cover = view
        coverSince = SystemClock.uptimeMillis()
        startOver() // the 2 minutes begin now, however long the page before was read
        return view
    }

    private fun uncover() {
        cancelTry()
        handler.removeCallbacks(watch)
        val view = cover ?: return
        cover = null
        (view.parent as? ViewGroup)?.removeView(view)
        webView.importantForAccessibility = View.IMPORTANT_FOR_ACCESSIBILITY_AUTO
        webView.isFocusable = true
        webView.isFocusableInTouchMode = true
    }

    companion object {
        const val PAGE_APP = "app"
        const val PAGE_OFFLINE = "offline"

        /** The static Bots page before its script ran, which then shows the phone's copy or that it has none. */
        const val PAGE_STARTING = "starting"
        /** Any other page: loaded, the answer to an error, or not loaded yet. */
        const val PAGE_LOADED = "page"
        const val PAGE_ERROR = "error"
        private const val PAGE_LOADING = "loading"

        /**
         * What the document in the WebView is, and its age in ms. A status that the WebView does not tell (before
         * version 109, or its own error page) counts as an error.
         */
        private const val LOOK = "(function(){var a=document.getElementById('bots-next'),e=a||document.body," +
            "t=e?e.textContent.trim():'',n=performance.getEntriesByType('navigation')[0],s=n&&n.responseStatus||0;" +
            "return (t==='${RestartPolicy.OFFLINE_TEXT}'?'$PAGE_OFFLINE':" +
            "a?(a.dataset.offlineShell&&!a.firstChild?'$PAGE_STARTING':'$PAGE_APP'):" +
            "document.readyState!=='complete'?'$PAGE_LOADING':s>0&&s<400?'$PAGE_LOADED':'$PAGE_ERROR')" +
            "+' '+Math.round(performance.now())})()"
    }
}
