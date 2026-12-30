package com.zachlatta.intelligence

import android.content.Context
import android.content.SharedPreferences
import java.net.URI
import java.util.UUID

object UrlNormalizer {
    /**
     * Normalizes a user-entered Intelligence server URL to scheme + host (+ optional port),
     * stripping trailing slashes. Returns null if invalid, also for a port that cannot be: WebView and
     * its cookie store end the app on one.
     */
    fun normalizeServerUrl(raw: String?): String? {
        val trimmed = raw?.trim().orEmpty()
        if (trimmed.isEmpty()) return null
        val withScheme = if (trimmed.contains("://")) {
            trimmed
        } else {
            "https://$trimmed"
        }
        return try {
            val uri = URI(withScheme)
            val scheme = uri.scheme?.lowercase() ?: return null
            if (scheme != "http" && scheme != "https") return null
            val host = uri.host ?: return null
            if (host.isBlank()) return null
            if (uri.port != -1 && uri.port !in 1..65535) return null
            val port = if (uri.port != -1) ":${uri.port}" else ""
            "$scheme://$host$port"
        } catch (_: Exception) {
            null
        }
    }

    /**
     * Checks whether [candidateUrl] is an http/https URL whose scheme, host, and effective port
     * match [serverUrl]. Rejects javascript:, file:, data:, blank, and foreign origins.
     */
    fun isSameOrigin(serverUrl: String, candidateUrl: String?): Boolean {
        val base = normalizeServerUrl(serverUrl) ?: return false
        val raw = candidateUrl?.trim().orEmpty()
        if (raw.isEmpty()) return false
        return try {
            val s = URI(base)
            val c = URI(raw)
            val scheme = c.scheme?.lowercase() ?: return false
            if (scheme != "http" && scheme != "https") return false
            val host = c.host ?: return false
            if (host.isBlank()) return false
            s.scheme.equals(scheme, ignoreCase = true) &&
                s.host.equals(host, ignoreCase = true) &&
                effectivePort(s) == effectivePort(c)
        } catch (_: Exception) {
            false
        }
    }

    /**
     * Validates an external/intent [targetUrl] against the configured [serverUrl].
     * Accepts only:
     *  - http/https URLs matching [serverUrl]'s origin (scheme + host + effective port)
     *  - root-relative paths starting with a single "/" (resolved against [serverUrl])
     * Rejects javascript:, file:, data:, protocol-relative "//...", and foreign origins.
     */
    fun validatedTargetUrl(serverUrl: String, targetUrl: String?): String? {
        val base = normalizeServerUrl(serverUrl) ?: return null
        val raw = targetUrl?.trim().orEmpty()
        if (raw.isEmpty()) return null
        if (raw.startsWith("//") || raw.contains('\\')) return null
        val candidate = if (raw.startsWith("/")) "$base$raw" else raw
        return if (isSameOrigin(base, candidate)) candidate else null
    }

    /**
     * The web origin ("scheme://host[:port]") of an http/https [url], with default ports omitted,
     * in the form WebView origin rules expect. Null for anything else.
     */
    fun originOf(url: String?): String? {
        val raw = url?.trim().orEmpty()
        if (raw.isEmpty()) return null
        return try {
            val u = URI(raw)
            val scheme = u.scheme?.lowercase() ?: return null
            if (scheme != "http" && scheme != "https") return null
            val host = u.host?.lowercase()?.takeIf { it.isNotBlank() } ?: return null
            val defaultPort = if (scheme == "https") 443 else 80
            if (u.port == -1 || u.port == defaultPort) "$scheme://$host" else "$scheme://$host:${u.port}"
        } catch (_: Exception) {
            null
        }
    }

    private fun effectivePort(u: URI): Int {
        if (u.port != -1) return u.port
        return if (u.scheme.equals("https", ignoreCase = true)) 443 else 80
    }

    /**
     * Normalizes [serverUrl] and appends [startPath] (e.g. "" -> "https://host",
     * "/bots" -> "https://host/bots").
     */
    fun startUrl(serverUrl: String, startPath: String): String {
        val base = normalizeServerUrl(serverUrl) ?: serverUrl.trim().trimEnd('/')
        val path = startPath.trim()
        if (path.isEmpty() || path == "/") return base
        val normalizedPath = if (path.startsWith("/")) path else "/$path"
        return "$base$normalizedPath"
    }

    /**
     * Returns true when [url] is same-origin with [serverUrl] and its path is /bots or /bots/.
     */
    fun isBotsRootUrl(serverUrl: String, url: String?): Boolean {
        if (!isSameOrigin(serverUrl, url)) return false
        return try {
            val path = URI(url!!.trim()).path.orEmpty()
            path == "/bots" || path == "/bots/"
        } catch (_: Exception) {
            false
        }
    }

    /**
     * When [botsOnly] is true and [url] is same-origin with path "/" or "" (for example a
     * post-login redirect to "/"), returns true so the app lands on <serverUrl>/bots.
     * Leaves /login, /bots/..., /workflow-proposals/..., /workflow-runs/..., etc. alone.
     */
    fun shouldRedirectHomeToBots(serverUrl: String, url: String?, botsOnly: Boolean): Boolean {
        if (!botsOnly || !isSameOrigin(serverUrl, url)) return false
        return try {
            val path = URI(url!!.trim()).path.orEmpty()
            path.isEmpty() || path == "/"
        } catch (_: Exception) {
            false
        }
    }

    /**
     * Resolves a relative notification path (e.g. "/workflow-runs/<id>#reply") against serverUrl.
     */
    fun resolveTargetUrl(serverUrl: String, relativeOrPath: String): String {
        val base = serverUrl.trimEnd('/')
        val path = relativeOrPath.trim()
        if (path.isEmpty()) return base
        if (path.startsWith("http://", ignoreCase = true) || path.startsWith("https://", ignoreCase = true)) {
            return path
        }
        return if (path.startsWith("/")) "$base$path" else "$base/$path"
    }

    /**
     * Extracts a conversation ID from a loaded WebView URL or relative path if it points at a
     * workflow run (/workflow-runs/<id>) or a bot chat (/bots/<slug>).
     */
    fun conversationIdFromUrl(url: String?): String? {
        if (url.isNullOrBlank()) return null
        return try {
            val path = URI(url.trim()).path ?: return null
            val parts = path.trim('/').split('/')
            when {
                parts.size >= 2 && parts[0] == "workflow-runs" && parts[1].isNotBlank() -> "workflow-${parts[1]}"
                parts.size >= 2 && parts[0] == "bots" && parts[1].isNotBlank() -> "bot-${parts[1]}"
                else -> null
            }
        } catch (_: Exception) {
            null
        }
    }

    /**
     * The conversation whose chat [url] shows, or null where it shows something else of it: a bot's
     * document (/bots/<slug>/pages/<name>) is read in place of its chat, and /bots/channels is no bot.
     */
    fun chatFromUrl(url: String?): String? {
        val id = conversationIdFromUrl(url) ?: return null
        val parts = URI(url!!.trim()).path.split('/').filter { it.isNotEmpty() }
        val isDocument = parts[0] == "bots" && parts.size >= 4 && parts[2] == "pages"
        val isChannel = parts[0] == "bots" && parts[1] == "channels"
        return id.takeUnless { isDocument || isChannel }
    }
}

class AppPrefs(context: Context) {
    private val prefs: SharedPreferences =
        context.applicationContext.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE)

    /** "" when there is none, or when an older version saved one that is not valid. */
    var serverUrl: String
        get() = prefs.getString(KEY_SERVER_URL, "").orEmpty().takeIf { UrlNormalizer.normalizeServerUrl(it) != null }.orEmpty()
        set(value) {
            prefs.edit().putString(KEY_SERVER_URL, value).apply()
        }

    var suppressPhoneWebPush: Boolean
        get() = prefs.getBoolean(KEY_SUPPRESS_WEB_PUSH, !BuildConfig.BOTS_ONLY)
        set(value) {
            prefs.edit().putBoolean(KEY_SUPPRESS_WEB_PUSH, value).apply()
        }

    var lastEventId: String
        get() = prefs.getString(KEY_LAST_EVENT_ID, "") ?: ""
        set(value) {
            prefs.edit().putString(KEY_LAST_EVENT_ID, value).apply()
        }

    var quietStartMinutes: Int
        get() = prefs.getInt(KEY_QUIET_START_MINUTES, QuietWindow.DEFAULT_START_MINUTES)
        set(value) {
            prefs.edit().putInt(KEY_QUIET_START_MINUTES, QuietWindow.normalizeMinutes(value)).apply()
        }

    var quietEndMinutes: Int
        get() = prefs.getInt(KEY_QUIET_END_MINUTES, QuietWindow.DEFAULT_END_MINUTES)
        set(value) {
            prefs.edit().putInt(KEY_QUIET_END_MINUTES, QuietWindow.normalizeMinutes(value)).apply()
        }

    var needsUnreadReplay: Boolean
        get() = prefs.getBoolean(KEY_NEEDS_UNREAD_REPLAY, false)
        set(value) {
            prefs.edit().putBoolean(KEY_NEEDS_UNREAD_REPLAY, value).apply()
        }

    var lastAppVersionCode: Int
        get() = prefs.getInt(KEY_LAST_APP_VERSION_CODE, 0)
        set(value) {
            prefs.edit().putInt(KEY_LAST_APP_VERSION_CODE, value).apply()
        }

    fun getOrCreateClientId(): String {
        val existing = prefs.getString(KEY_CLIENT_ID, null)
        if (!existing.isNullOrBlank()) return existing
        val created = "android-" + UUID.randomUUID().toString()
        prefs.edit().putString(KEY_CLIENT_ID, created).apply()
        return created
    }

    companion object {
        private const val PREFS_NAME = "intelligence_prefs"
        private const val KEY_SERVER_URL = "server_url"
        private const val KEY_CLIENT_ID = "client_id"
        private const val KEY_SUPPRESS_WEB_PUSH = "suppress_phone_web_push"
        private const val KEY_LAST_EVENT_ID = "last_event_id"
        private const val KEY_QUIET_START_MINUTES = "quiet_start_minutes"
        private const val KEY_QUIET_END_MINUTES = "quiet_end_minutes"
        private const val KEY_NEEDS_UNREAD_REPLAY = "needs_unread_replay"
        private const val KEY_LAST_APP_VERSION_CODE = "last_app_version_code"
    }
}
