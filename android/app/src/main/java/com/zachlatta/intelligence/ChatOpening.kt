package com.zachlatta.intelligence

import org.json.JSONObject

/**
 * Tells, for one window, whether a person brought the chat it shows to the front, and when. Only that
 * stops a sounding emergency: a page that loads, reloads or is rebuilt, a window that Android builds
 * anew or uncovers, another app that starts this one and a screen that turns on show the chat too, with
 * nobody there.
 *
 * Android does not say why a window comes back. Without a sign of a person the window waits for the
 * first touch in the chat ([confirmed]) and the alarm goes on until then.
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

    /** When the window came to the front with no sign of a person, and what it showed first. */
    private var cameBackAt: Long? = null
    private var cameBackOn: String? = null
    private var isBackPageKnown = false

    /** The chat a person chose in the page and when, until the page is there. */
    private var selection: Pair<String, Long>? = null
    private var chat: String? = null

    /** A new window; [byPerson] when only a tap can have made it. */
    fun created(byPerson: Boolean) = if (byPerson) opened() else cameBack()

    /** A window that Android builds anew from its state: [rebuiltInPlace], or after it dropped it. */
    fun recreated(rebuiltInPlace: Boolean, leftByPerson: Boolean) {
        if (leftByPerson) opened() else if (!rebuiltInPlace) cameBack()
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
        cameBackAt = null
        lostTop = false
    }

    fun stopped(toRebuild: Boolean) {
        isStopped = true
        isRebuilt = toRebuild
        selection = null
    }

    fun resumed() {
        val byPerson = isStopped && leftByPerson && !startedByOther
        val unclear = isStopped || leftByPerson || startedByOther
        isStopped = false
        isRebuilt = false
        leftByPerson = false
        startedByOther = false
        if (openedAt != null) return
        // Left but only paused: Android's own dialogs do that too, and some close by themselves.
        if (byPerson) opened() else if (unclear) cameBack()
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
     * A person touched the chat on screen, or Android says they opened its bubble: the time the chat came
     * to the front if that was unclear until now, else null.
     */
    fun confirmed(): Long? {
        val at = cameBackAt ?: return null
        if (chat == null || chat != cameBackOn) return null
        cameBackAt = null
        return at
    }

    /** Whether the window came back to its chat and nothing says yet that a person did it. */
    val isUnclear: Boolean get() = cameBackAt != null && chat != null && chat == cameBackOn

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
        cameBackAt = null
    }

    private fun cameBack() {
        cameBackAt = uptimeMs()
        isBackPageKnown = false
    }
}

/** A person's own move from one page to another, as [PageSelections.SCRIPT] tells it. */
data class PageSelection(val from: String, val to: String, val atUptimeMs: Long)

/**
 * What a person chooses in the web page. The page moves by itself too, and a touch near such a move says
 * nothing about it. So [SCRIPT], run before the page's own scripts, tells only of moves made while the
 * browser handles a person's own click or key, each with where it goes.
 */
object PageSelections {
    const val LISTENER_NAME = "IntelligenceSelections"

    val SCRIPT = """
        (() => {
          const port = window.$LISTENER_NAME;
          if (!port || window !== window.top) return;
          const kinds = ["click", "keydown", "keyup", "pointerup", "mouseup", "touchend", "submit"];
          // the event being handled right now, if it is a person's; a script's own click is not trusted
          const input = () => { const e = window.event; return e && e.isTrusted && kinds.includes(e.type) ? e : null; };
          const tell = (from, to, at) => {
            if (from !== to) port.postMessage(JSON.stringify({ from, to, ageMs: performance.now() - at }));
          };
          for (const name of ["pushState", "replaceState"]) {
            const move = history[name];
            history[name] = function (...args) {
              const from = location.href, e = input();
              const done = move.apply(this, args);
              if (e) tell(from, location.href, e.timeStamp);
              return done;
            };
          }
          let back = null;
          for (const name of ["back", "forward", "go"]) {
            const move = history[name];
            history[name] = function (...args) {
              const e = input();
              back = e && { from: location.href, at: e.timeStamp };
              return move.apply(this, args);
            };
          }
          addEventListener("popstate", () => {
            const by = back;
            back = null;
            if (by) tell(by.from, location.href, by.at);
          });
          addEventListener("click", (e) => {
            if (!e.isTrusted || e.defaultPrevented) return;
            const link = e.composedPath().find((n) => n instanceof HTMLAnchorElement && n.href);
            if (link && (!link.target || link.target === "_self") && !link.hasAttribute("download")) tell(location.href, link.href, e.timeStamp);
          });
        })();
    """.trimIndent()

    /** The move [raw] tells of, or null unless the server's own page in the main frame sent it. */
    fun parse(serverUrl: String, sourceOrigin: String?, isMainFrame: Boolean, raw: String?, nowUptimeMs: Long): PageSelection? {
        if (!isMainFrame || raw == null || !UrlNormalizer.isSameOrigin(serverUrl, sourceOrigin)) return null
        return try {
            val o = JSONObject(raw)
            val to = o.getString("to")
            if (!UrlNormalizer.isSameOrigin(serverUrl, to)) return null
            PageSelection(o.getString("from"), to, nowUptimeMs - o.getDouble("ageMs").toLong().coerceAtLeast(0))
        } catch (_: org.json.JSONException) {
            null
        }
    }
}
