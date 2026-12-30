package com.zachlatta.intelligence

import java.net.URI

/**
 * The one page of another site that stays in the app: PDW's sign-in, from which the browser comes back to the
 * server with a code. Any other outside address opens the phone's browser, from which it could not come back.
 *
 * Which site is PDW is the server's to say. Its page, about to go there, posts the origin to [LISTENER_NAME]
 * and waits to hear it back: so the app knows it before the page leaves.
 */
object PDWSignIn {
    const val LISTENER_NAME = "IntelligenceSignIn"
    private const val PATH = "/oauth/authorize"
    private val ORIGIN = Regex("""https://[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[1-9][0-9]{0,4})?""")

    /** The origin in a message from the main page of [server], or null for a message that is not to be believed. */
    fun originFrom(server: String, sourceOrigin: String?, isMainFrame: Boolean, data: String?): String? {
        if (!isMainFrame || !UrlNormalizer.isSameOrigin(server, sourceOrigin) || data == null) return null
        return data.takeIf { ORIGIN.matches(it) && !it.endsWith(":443") && !UrlNormalizer.isSameOrigin(server, it) }
    }

    /** Whether a load of [url] is [origin]'s sign-in page, as the page of the whole window. */
    fun staysHere(origin: String?, url: String, isMainFrame: Boolean): Boolean {
        if (origin == null || !isMainFrame) return false
        // The address as it is written: what follows the origin must be the path and then nothing or a query.
        if (!url.startsWith(origin + PATH)) return false
        val rest = url.substring(origin.length + PATH.length)
        if (rest.isNotEmpty() && rest[0] != '?') return false
        return try {
            val uri = URI(url)
            uri.rawUserInfo == null && uri.rawPath == PATH && UrlNormalizer.originOf(url) == origin
        } catch (_: Exception) {
            false
        }
    }
}
