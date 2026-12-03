package com.zachlatta.intelligence

import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import java.util.concurrent.TimeUnit

/**
 * A notification button's tap (Retry on a run where nothing ran): MainActivity POSTs the action's
 * same-origin /api/ route with the WebView's session cookie, as the web page's own Retry does, then
 * opens the page the route names (Location: the new run), or the notice's own page if it refused.
 */
object NotificationActions {

    private val client: OkHttpClient by lazy {
        OkHttpClient.Builder()
            .connectTimeout(15, TimeUnit.SECONDS)
            .readTimeout(30, TimeUnit.SECONDS)
            .followRedirects(false)
            .build()
    }

    /** Whether [path] is a root-relative route under /api/ (never protocol-relative). */
    fun isApiPath(path: String?): Boolean {
        val p = path?.trim().orEmpty()
        return p.startsWith("/api/") && !p.startsWith("//")
    }

    /** The absolute URL to POST for [actionUrl] on [serverUrl], or null unless it is the server's own /api/ route. */
    fun postUrl(serverUrl: String, actionUrl: String?): String? {
        if (!isApiPath(actionUrl)) return null
        return UrlNormalizer.validatedTargetUrl(serverUrl, actionUrl)
    }

    /**
     * The page to open after the POST answered [code] (0: it did not complete): [location] when the
     * route accepted it and pointed at a page on the server, otherwise [fallbackUrl], otherwise the server.
     */
    fun pageAfterPost(serverUrl: String, code: Int, location: String?, fallbackUrl: String?): String {
        if (code in 200..299) {
            UrlNormalizer.validatedTargetUrl(serverUrl, location)?.let { return it }
        }
        return UrlNormalizer.validatedTargetUrl(serverUrl, fallbackUrl)
            ?: UrlNormalizer.normalizeServerUrl(serverUrl)
            ?: serverUrl
    }

    /** POSTs [actionUrl] with [cookie] and returns the page to open. Call it off the main thread. */
    fun perform(serverUrl: String, actionUrl: String?, cookie: String, fallbackUrl: String?): String {
        val url = postUrl(serverUrl, actionUrl) ?: return pageAfterPost(serverUrl, 0, null, fallbackUrl)
        val request = Request.Builder()
            .url(url)
            .header("Cookie", cookie)
            .header("Accept", "application/json")
            .post("{}".toRequestBody("application/json".toMediaType()))
            .build()
        return try {
            client.newCall(request).execute().use { resp ->
                pageAfterPost(serverUrl, resp.code, resp.header("Location"), fallbackUrl)
            }
        } catch (_: Exception) {
            pageAfterPost(serverUrl, 0, null, fallbackUrl)
        }
    }
}
