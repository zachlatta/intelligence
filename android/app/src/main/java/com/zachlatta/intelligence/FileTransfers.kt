package com.zachlatta.intelligence

import org.json.JSONObject
import java.util.Base64

/**
 * Plain helpers behind WebView uploads (<input type="file">) and downloads (<a download>),
 * kept free of Android types so they run in JVM unit tests.
 */
object FileTransfers {

    const val DEFAULT_FILE_NAME = "download"
    const val DEFAULT_MIME_TYPE = "application/octet-stream"
    private const val MAX_FILE_NAME = 120

    /** What [blobFetchScript] returns synchronously to evaluateJavascript's callback. */
    const val SCRIPT_STARTED = "started"
    const val SCRIPT_NO_LISTENER = "no-listener"

    enum class ListenerChange { NONE, ADD, REPLACE, REMOVE }

    /**
     * How to bring the download listener, now allowed for origin [registered], in line with the
     * server origin [wanted]. The listener is injected only into pages loaded after it is added,
     * so apply this before every load.
     */
    fun listenerChange(registered: String?, wanted: String?): ListenerChange = when {
        registered == wanted -> ListenerChange.NONE
        registered == null -> ListenerChange.ADD
        wanted == null -> ListenerChange.REMOVE
        else -> ListenerChange.REPLACE
    }

    /** True when evaluateJavascript's [result] (a JSON value) says the page had no listener. */
    fun scriptFoundNoListener(result: String?): Boolean = result == JSONObject.quote(SCRIPT_NO_LISTENER)

    data class BlobDownload(val name: String, val mimeType: String, val bytes: ByteArray)

    /**
     * MIME types from a file input's accept attribute (WebView splits it inconsistently, so a
     * value may itself be comma-separated). File extensions like ".pdf" and wildcards that mean
     * "anything" are dropped: an empty list means no filter.
     */
    fun chooserMimeTypes(acceptTypes: Array<String>?): List<String> =
        acceptTypes.orEmpty()
            .flatMap { it.split(',') }
            .map { it.trim().lowercase() }
            .filter { it.contains('/') && it != "*/*" }
            .distinct()

    /** The Intent type for [mimeTypes]: the one type when there is one, else anything. */
    fun chooserIntentType(mimeTypes: List<String>): String = mimeTypes.singleOrNull() ?: "*/*"

    /**
     * What the picker returned. Null on cancel or empty result: WebView needs that null to reset
     * the input, or later taps do nothing until a reload. Multiple selections come in clipData.
     */
    fun <T> chosen(resultOk: Boolean, single: T?, multiple: List<T>): List<T>? {
        if (!resultOk) return null
        if (multiple.isNotEmpty()) return multiple
        return single?.let { listOf(it) }
    }

    /** A file name safe for the Downloads collection: no directories, control or reserved characters. */
    fun safeFileName(raw: String?): String {
        val base = raw.orEmpty().substringAfterLast('/').substringAfterLast('\\')
        val cleaned = buildString {
            for (ch in base) {
                append(if (ch.code < 0x20 || ch.code == 0x7f || ch in ":*?\"<>|") '_' else ch)
            }
        }.trim()
        if (cleaned.isEmpty() || cleaned.all { it == '.' }) return DEFAULT_FILE_NAME
        if (cleaned.length <= MAX_FILE_NAME) return cleaned
        val dot = cleaned.lastIndexOf('.')
        val ext = if (dot > 0 && cleaned.length - dot <= 16) cleaned.substring(dot) else ""
        return cleaned.take(MAX_FILE_NAME - ext.length) + ext
    }

    /** Parses the {name, type, data(base64)} message the blob fetch script posts. Null on error. */
    fun decodeBlobDownload(message: String): BlobDownload? = try {
        val obj = JSONObject(message)
        if (obj.has("error") || !obj.has("data")) {
            null
        } else {
            BlobDownload(
                name = safeFileName(obj.optString("name")),
                mimeType = obj.optString("type").ifBlank { DEFAULT_MIME_TYPE },
                bytes = Base64.getDecoder().decode(obj.getString("data")),
            )
        }
    } catch (_: Exception) {
        null
    }

    /**
     * JavaScript that reads blob [url] in the page and posts it to the [listener] object. The
     * file name comes from the <a download> link that points at the blob, as WebView does not
     * pass the download attribute to the DownloadListener. Returns [SCRIPT_NO_LISTENER] at once
     * when the page has no listener (it was loaded before one was added for its origin), else
     * [SCRIPT_STARTED]; errors after that are posted as {error}.
     */
    fun blobFetchScript(url: String, listener: String): String {
        val quoted = JSONObject.quote(url)
        return """
            (() => {
              if (typeof $listener === 'undefined' || typeof $listener.postMessage !== 'function') {
                return '$SCRIPT_NO_LISTENER';
              }
              const post = (msg) => {
                try { $listener.postMessage(JSON.stringify(msg)); } catch (_) {}
              };
              const url = $quoted;
              (async () => {
                try {
                  const link = Array.from(document.querySelectorAll('a[download]')).find((a) => a.href === url);
                  const name = (link && link.getAttribute('download')) || '';
                  const blob = await (await fetch(url)).blob();
                  const data = await new Promise((resolve, reject) => {
                    const r = new FileReader();
                    r.onload = () => resolve(String(r.result).split(',')[1] || '');
                    r.onerror = () => reject(r.error);
                    r.readAsDataURL(blob);
                  });
                  post({ name, type: blob.type || '', data });
                } catch (e) {
                  post({ error: String(e) });
                }
              })();
              return '$SCRIPT_STARTED';
            })();
        """.trimIndent()
    }
}
