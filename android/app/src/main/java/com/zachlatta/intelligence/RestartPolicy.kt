package com.zachlatta.intelligence

import java.net.URLDecoder

/** When [RestartScreen] covers a page that did not load, and when it tries the page again. */
object RestartPolicy {
    enum class Trouble { RESTARTING, NO_CONNECTION }

    /** What the WebView asked for: [mainPage] is false for a part of a page, a frame included. */
    data class Request(val url: String, val mainPage: Boolean, val method: String)

    /** Distinguishes the server's own 404 and 5xx responses from a proxy's. */
    const val APP_HEADER = "X-Intelligence-App"

    /** What sw.js, and its static Bots page, say when they can reach nobody and have no copy. */
    const val OFFLINE_TEXT = "Offline — Intelligence could not reach the server."

    const val TRY_FOR_MS = 120_000L

    /** How often the screen looks at what is below it. */
    const val LOOK_EVERY_MS = 2_000L
    private val FIRST_WAITS_MS = longArrayOf(2_000, 4_000, 8_000)
    private const val WAIT_MS = 10_000L
    private val TRY_LIMITS_MS = longArrayOf(15_000, 30_000, 60_000)

    // The values of WebViewClient.ERROR_*.
    private const val ERROR_UNKNOWN = -1
    private const val ERROR_HOST_LOOKUP = -2
    private const val ERROR_CONNECT = -6
    private const val ERROR_IO = -7
    private const val ERROR_TIMEOUT = -8

    /** The ones among the errors WebView has no code for that say the connection was lost. */
    private val LOST_CONNECTION = listOf(
        "ERR_EMPTY_RESPONSE", "ERR_CONNECTION_", "ERR_INTERNET_DISCONNECTED", "ERR_NETWORK_CHANGED",
        "ERR_NETWORK_IO_SUSPENDED", "ERR_HTTP2_PROTOCOL_ERROR", "ERR_HTTP2_PING_FAILED", "ERR_QUIC_PROTOCOL_ERROR",
    )

    /** The trouble in an answer of [status] with [headers] to [request], or null for one to leave as it is. */
    fun answered(server: String, request: Request, status: Int, headers: Map<String, String>?): Trouble? {
        if (!isOurs(server, request)) return null
        if (status != 404 && status !in 500..599) return null
        if (headers.orEmpty().any { (name, value) -> name.equals(APP_HEADER, ignoreCase = true) && value.isNotBlank() }) return null
        return Trouble.RESTARTING
    }

    /**
     * The trouble in a [request] that failed with WebView's [code] and its [description] ("net::ERR_…"), or
     * null for a failure that is not a lost connection: a bad certificate, a redirect loop, a load that was
     * stopped or replaced.
     */
    fun unanswered(server: String, request: Request, code: Int, description: String?): Trouble? {
        if (!isOurs(server, request)) return null
        val lost = when (code) {
            ERROR_HOST_LOOKUP, ERROR_CONNECT, ERROR_IO, ERROR_TIMEOUT -> true
            ERROR_UNKNOWN -> LOST_CONNECTION.any { description.orEmpty().contains(it) }
            else -> false
        }
        return if (lost) Trouble.NO_CONNECTION else null
    }

    private fun isOurs(server: String, request: Request): Boolean {
        val address = withoutQuery(request.url)
        return request.mainPage && UrlNormalizer.isSameOrigin(server, address) && pathOf(address) != "/login"
    }

    /** Only a page that was asked for is asked for again; what was sent never is. */
    fun repeats(method: String): Boolean = method.equals("GET", ignoreCase = true)

    /** Whether [url] is a Bots page, which can come from the phone's own copy though the server is away. */
    fun isBots(server: String, url: String?): Boolean {
        val address = withoutQuery(url.orEmpty())
        val path = pathOf(address)
        return UrlNormalizer.isSameOrigin(server, address) && (path == "/bots" || path.startsWith("/bots/"))
    }

    /** Whether [url] is a page of [server]. */
    fun isOn(server: String, url: String): Boolean = UrlNormalizer.isSameOrigin(server, withoutQuery(url))

    /** Compares paths and queries on the same server, ignoring fragments and differences in URL encoding. */
    fun samePage(a: String, b: String): Boolean = pageOf(a) == pageOf(b)

    private fun pageOf(url: String): String {
        val page = url.substringBefore('#')
        val query = page.substringAfter('?', "")
        val raw = pathOf(page.substringBefore('?')) + "?" + query
        return try {
            URLDecoder.decode(raw, "UTF-8")
        } catch (_: IllegalArgumentException) {
            raw
        }
    }

    // A query can hold characters that java.net.URI refuses.
    private fun withoutQuery(url: String): String = url.substringBefore('#').substringBefore('?')

    private fun pathOf(address: String): String =
        address.substringAfter("://", "").let { if ('/' in it) "/" + it.substringAfter('/') else "/" }.trimEnd('/')

    /**
     * How long to wait before the next try after [tries] of them, with the screen in front for [frontMs] so
     * far; null when it is for the person to try.
     */
    fun waitMs(tries: Int, frontMs: Long): Long? {
        val wait = FIRST_WAITS_MS.getOrElse(tries) { WAIT_MS }
        return wait.takeIf { frontMs + it <= TRY_FOR_MS }
    }

    /**
     * How long a try may go without any answer before the next takes its place, after [unanswered] such tries;
     * null when it is not cut off. The first limit is well over the 1 to 3 seconds a page takes on a phone. Each
     * is twice the one before, so a slow page is cut off three times at most and then has all the time it needs.
     */
    fun tryLimitMs(unanswered: Int, frontMs: Long): Long? =
        TRY_LIMITS_MS.getOrNull(unanswered)?.takeIf { frontMs + it <= TRY_FOR_MS }
}
