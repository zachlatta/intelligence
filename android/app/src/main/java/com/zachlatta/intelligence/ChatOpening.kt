package com.zachlatta.intelligence

import android.view.KeyEvent
import android.view.MotionEvent
import org.json.JSONObject
import kotlin.math.hypot

/**
 * Tells, for one window, whether a person brought the chat it shows to the front, and when. Only that
 * stops a sounding emergency: a page that loads, reloads or is rebuilt, a window that Android builds
 * anew or uncovers, another app that starts this one and a screen that turns on show the chat too, with
 * nobody there.
 *
 * Android does not say why a window comes back. Without a sign of a person the window waits for the
 * first touch in the chat ([touched]) and the alarm goes on until then.
 *
 * Times are the phone's uptime in ms. A chat is what [UrlNormalizer.chatFromUrl] gives, null for a page
 * that is none.
 */
class ChatOpening(private val uptimeMs: () -> Long) {
    /** Whether a person left this window; kept for when Android drops it and builds it anew. */
    var leftByPerson = false
        private set

    /** Whether Android stopped this window only to build it anew in place. */
    var isRebuilt = false
        private set

    private var isStopped = false
    private var startedByOther = false
    private var lostTop = false

    /** When a person brought the window to the front; it opens the first chat the window then shows. */
    private var openedAt: Long? = null

    /** The window came to the front with no sign of a person, and what it showed first then. */
    private var isUnclear = false
    private var cameBackOn: String? = null
    private var isBackPageKnown = false

    /** The chat a person chose in the page and when, until the page is there. */
    private var selection: Pair<String, Long>? = null
    private var chat: String? = null

    /** A new window; [byPerson] when only a tap can have made it. */
    fun created(byPerson: Boolean) = if (byPerson) opened() else cameBack()

    /** A window that Android builds anew from its state: [rebuiltInPlace], or after it dropped it. */
    fun recreated(rebuiltInPlace: Boolean, leftByPerson: Boolean) {
        // Built anew in place, it never went away, also when Android's "user leaving" came before.
        if (leftByPerson && !rebuiltInPlace) opened() else cameBack()
    }

    /** The window was asked to show something: [byPerson] by a tap on a notice or shortcut, else by any app. */
    fun newIntent(byPerson: Boolean) {
        if (byPerson) {
            opened()
        } else {
            openedAt = null
            startedByOther = true
        }
    }

    /** Android's "user leaving": Home, the recent apps, or something opened from here. */
    fun leaving() {
        leftByPerson = true
    }

    fun paused() {
        lostTop = false
    }

    fun stopped(toRebuild: Boolean) {
        isStopped = true
        isRebuilt = toRebuild
        selection = null
    }

    fun resumed() {
        val byPerson = isStopped && leftByPerson && !startedByOther
        isStopped = false
        isRebuilt = false
        leftByPerson = false
        startedByOther = false
        if (openedAt != null) return
        // Left but only paused: Android's own dialogs do that too, and some close by themselves.
        if (byPerson) opened() else cameBack()
    }

    /** Another window is in use while this one stays resumed, as in the list of recent apps. */
    fun topLost() {
        lostTop = true
    }

    /** This window is in use again; reports whether that is a person coming back to it. */
    fun topRegained(): Boolean {
        val back = lostTop
        lostTop = false
        if (back) opened()
        return back
    }

    /**
     * A person touched the page at [at]. Returns [at] when that is the first touch in the chat the window
     * came back to with no sign of a person, else null.
     */
    fun touched(at: Long): Long? {
        if (!isUnclear || chat == null || chat != cameBackOn) return null
        isUnclear = false
        return at
    }

    /**
     * A person went from [from] to [to] at [at], by a click or key in the page or by Back. The page may
     * be there already or come much later. Returns [at] if it is there, as a chat they opened.
     */
    fun selected(from: String?, to: String?, at: Long): Long? {
        selection = null
        if (to == null || to == from) return null
        if (to == chat) return at
        selection = to to at
        return null
    }

    /**
     * The window in front shows [shown]. The time a person brought it to the front, or null when it was
     * there already or came by itself.
     */
    fun shown(shown: String?): Long? {
        val moved = shown != chat
        chat = shown
        if (!isBackPageKnown) {
            isBackPageKnown = true
            cameBackOn = shown
        }
        val byWindow = openedAt
        openedAt = null
        val bySelection = selection?.takeIf { moved && it.first == shown }?.second
        // Any other page ends what was chosen: a redirect after it does not count.
        if (moved) selection = null
        return if (shown == null) null else byWindow ?: bySelection
    }

    private fun opened() {
        openedAt = uptimeMs()
        isUnclear = false
    }

    private fun cameBack() {
        isUnclear = true
        isBackPageKnown = false
    }
}

/**
 * What Android itself saw a person do in the page: taps, and keys that can choose something. The page only
 * says where a choice leads, and any script in it can say so, so each such word needs a tap or key of its
 * own from here, a moment before it. That also tells when the person did it, however late the word comes.
 */
class PersonInputs(private val touchSlopPx: Int) {
    private val unused = ArrayDeque<Long>()
    private var downX = 0f
    private var downY = 0f
    private var isTap = false

    fun onTouch(e: MotionEvent) {
        when (e.actionMasked) {
            MotionEvent.ACTION_DOWN -> {
                downX = e.x
                downY = e.y
                isTap = true
            }
            // A second finger, or one that moves: a pinch, a scroll.
            MotionEvent.ACTION_POINTER_DOWN, MotionEvent.ACTION_CANCEL -> isTap = false
            MotionEvent.ACTION_MOVE, MotionEvent.ACTION_UP -> {
                if (hypot(e.x - downX, e.y - downY) > touchSlopPx) isTap = false
                if (e.actionMasked == MotionEvent.ACTION_UP && isTap) {
                    isTap = false
                    add(e.eventTime)
                }
            }
        }
    }

    fun onKey(e: KeyEvent) {
        if (e.action == KeyEvent.ACTION_DOWN && e.repeatCount == 0 && !e.isSystem && e.keyCode !in MOVING_KEYS &&
            !KeyEvent.isModifierKey(e.keyCode)
        ) {
            add(e.eventTime)
        }
    }

    /**
     * Uses up the tap or key that a page's word, come at [nowUptimeMs], can stand for; its time, or null
     * when there is none. The oldest first: a word that waited must not count as a later tap.
     */
    fun take(nowUptimeMs: Long): Long? {
        forgetBefore(nowUptimeMs)
        return unused.removeFirstOrNull()
    }

    private fun add(at: Long) {
        forgetBefore(at)
        unused.addLast(at)
    }

    private fun forgetBefore(nowUptimeMs: Long) {
        unused.removeAll { nowUptimeMs - it > WORD_WITHIN_MS }
    }

    private companion object {
        /** How long the page may take to handle a tap and say where it leads; the page it leads to may take longer. */
        const val WORD_WITHIN_MS = 2_000L

        /** They scroll or move the focus. */
        val MOVING_KEYS = setOf(
            KeyEvent.KEYCODE_DPAD_UP, KeyEvent.KEYCODE_DPAD_DOWN, KeyEvent.KEYCODE_DPAD_LEFT, KeyEvent.KEYCODE_DPAD_RIGHT,
            KeyEvent.KEYCODE_PAGE_UP, KeyEvent.KEYCODE_PAGE_DOWN, KeyEvent.KEYCODE_MOVE_HOME, KeyEvent.KEYCODE_MOVE_END,
            KeyEvent.KEYCODE_TAB,
        )
    }
}

/** A person's own move from one page to another, as [PageSelections.SCRIPT] tells it. */
data class PageSelection(val from: String, val to: String)

/**
 * What a person chooses in the web page. The page moves by itself too, and a touch near such a move says
 * nothing about it. So [SCRIPT], run before the page's own scripts, tells only of moves made while the
 * browser handles a person's own click or key, each with where it goes. Whether there was one is not for
 * the page to say: see [PersonInputs].
 */
object PageSelections {
    const val LISTENER_NAME = "IntelligenceSelections"

    val SCRIPT = """
        (() => {
          const port = window.$LISTENER_NAME;
          if (!port || window !== window.top) return;
          const kinds = ["click", "keydown", "keyup", "pointerup", "mouseup", "touchend", "submit"];
          // the event being handled right now, if it is a person's; a script's own click is not trusted
          const input = () => { const e = window.event; return !!e && e.isTrusted && kinds.includes(e.type); };
          // one word for each click or key: a move that the page corrects at once is one move
          let told = null;
          const tell = (from, to) => {
            if (told) { told.to = to; return; }
            told = { from, to };
            queueMicrotask(() => {
              const move = told;
              told = null;
              if (move.from !== move.to) port.postMessage(JSON.stringify(move));
            });
          };
          for (const name of ["pushState", "replaceState"]) {
            const move = history[name];
            history[name] = function (...args) {
              const from = location.href, mine = input();
              const done = move.apply(this, args);
              if (mine) tell(from, location.href);
              return done;
            };
          }
          let back = null;
          for (const name of ["back", "forward", "go"]) {
            const move = history[name];
            history[name] = function (...args) {
              back = input() && location.href;
              return move.apply(this, args);
            };
          }
          addEventListener("popstate", () => {
            const from = back;
            back = null;
            if (from) tell(from, location.href);
          });
          addEventListener("click", (e) => {
            if (!e.isTrusted || e.defaultPrevented) return;
            const link = e.composedPath().find((n) => n instanceof HTMLAnchorElement && n.href);
            if (link && (!link.target || link.target === "_self") && !link.hasAttribute("download")) tell(location.href, link.href);
          });
        })();
    """.trimIndent()

    /** The move [raw] tells of, or null unless the server's own page in the main frame sent it. */
    fun parse(serverUrl: String, sourceOrigin: String?, isMainFrame: Boolean, raw: String?): PageSelection? {
        if (!isMainFrame || raw == null || !UrlNormalizer.isSameOrigin(serverUrl, sourceOrigin)) return null
        return try {
            val o = JSONObject(raw)
            val to = o.getString("to")
            if (!UrlNormalizer.isSameOrigin(serverUrl, to)) return null
            PageSelection(o.getString("from"), to)
        } catch (_: org.json.JSONException) {
            null
        }
    }
}
