package com.zachlatta.intelligence

import android.content.Context
import android.content.SharedPreferences
import java.net.URI
import java.util.UUID

object UrlNormalizer {
    /**
     * Normalizes a user-entered Intelligence server URL to scheme + host (+ optional port),
     * stripping trailing slashes. Returns null if invalid.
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
            val port = if (uri.port != -1) ":${uri.port}" else ""
            "$scheme://$host$port"
        } catch (_: Exception) {
            null
        }
    }

    /**
     * Resolves a relative notification path (e.g. "/grimm/<id>#item-t1.2") against serverUrl.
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
     * Extracts a conversation ID from a loaded WebView URL if it points at a Grimm chat or workflow run.
     */
    fun conversationIdFromUrl(url: String?): String? {
        if (url.isNullOrBlank()) return null
        return try {
            val path = URI(url).path ?: return null
            val parts = path.trim('/').split('/')
            when {
                parts.size >= 2 && parts[0] == "grimm" && parts[1].isNotBlank() -> "grimm-${parts[1]}"
                parts.size >= 2 && parts[0] == "workflow-runs" && parts[1].isNotBlank() -> "workflow-${parts[1]}"
                else -> null
            }
        } catch (_: Exception) {
            null
        }
    }
}

class AppPrefs(context: Context) {
    private val prefs: SharedPreferences =
        context.applicationContext.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE)

    var serverUrl: String
        get() = prefs.getString(KEY_SERVER_URL, "") ?: ""
        set(value) {
            prefs.edit().putString(KEY_SERVER_URL, value).apply()
        }

    var suppressPhoneWebPush: Boolean
        get() = prefs.getBoolean(KEY_SUPPRESS_WEB_PUSH, true)
        set(value) {
            prefs.edit().putBoolean(KEY_SUPPRESS_WEB_PUSH, value).apply()
        }

    var lastEventId: String
        get() = prefs.getString(KEY_LAST_EVENT_ID, "") ?: ""
        set(value) {
            prefs.edit().putString(KEY_LAST_EVENT_ID, value).apply()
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
    }
}
