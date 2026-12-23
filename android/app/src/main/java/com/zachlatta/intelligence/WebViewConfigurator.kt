package com.zachlatta.intelligence

import android.Manifest
import android.annotation.SuppressLint
import android.app.Activity
import android.app.DownloadManager
import android.content.ActivityNotFoundException
import android.content.ContentValues
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Environment
import android.provider.MediaStore
import android.webkit.CookieManager
import android.webkit.PermissionRequest
import android.webkit.URLUtil
import android.webkit.ValueCallback
import android.webkit.WebChromeClient
import android.webkit.WebResourceRequest
import android.webkit.WebSettings
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.Toast
import androidx.activity.result.contract.ActivityResultContracts
import androidx.appcompat.app.AppCompatActivity
import androidx.core.app.ActivityCompat
import androidx.core.content.ContextCompat
import androidx.webkit.WebViewCompat
import androidx.webkit.WebViewFeature
import java.util.concurrent.Executors

/**
 * Shared WebView configuration for MainActivity:
 * - Enables JS, DOM storage, and WebAudio/MediaStream for AssemblyAI microphone dictation
 * - Appends IntelligenceAndroid/1.0 to the User-Agent so the web UI skips duplicate Web Push prompts
 * - Bridges WebChromeClient.onPermissionRequest(RESOURCE_AUDIO_CAPTURE) to Android RECORD_AUDIO permission
 * - Keeps same-origin navigation inside the WebView and wakes NotificationStreamService once signed in
 * - Opens the system picker for <input type="file"> (photos and files, single or multiple)
 * - Saves <a download> links: same-origin URLs through DownloadManager, blob: URLs by reading them in the page and writing them to Downloads
 *
 * Construct it in onCreate: it registers an activity result launcher, which must happen before
 * the activity is STARTED.
 */
class WebViewConfigurator(
    private val activity: AppCompatActivity,
    private val serverUrlProvider: () -> String,
    private val onUrlChanged: (String) -> Unit = {},
    /** Each address the page goes to, those it goes to without loading (one bot to another) included. */
    private val onAddress: (String) -> Unit = {},
) {
    private var pendingAudioRequest: PermissionRequest? = null
    private var pendingFileCallback: ValueCallback<Array<Uri>>? = null
    private var webView: WebView? = null

    /** The origin the blob download listener accepts, or null when none is registered. */
    private var downloadListenerOrigin: String? = null

    /** The origin the haptics listener accepts, or null when none is registered. */
    private var hapticsListenerOrigin: String? = null

    private val fileChooserLauncher = activity.registerForActivityResult(
        ActivityResultContracts.StartActivityForResult(),
    ) { result -> deliverChosenFiles(result.resultCode, result.data) }

    companion object {
        const val REQ_RECORD_AUDIO = 4102
        const val USER_AGENT_SUFFIX = " IntelligenceAndroid/1.0"
        const val BOTS_USER_AGENT_SUFFIX = " IntelligenceBotsAndroid/1.0"
        private const val DOWNLOAD_LISTENER = "IntelligenceDownloads"
        private const val CANT_SAVE_RELOAD = "Couldn't save the file. Reload the page and try again."
        private val saveExecutor = Executors.newSingleThreadExecutor()
    }

    @SuppressLint("SetJavaScriptEnabled")
    fun configure(webView: WebView) {
        this.webView = webView
        webView.setBackgroundColor(ContextCompat.getColor(activity, R.color.intelligence_surface))
        val cm = CookieManager.getInstance()
        cm.setAcceptCookie(true)
        cm.setAcceptThirdPartyCookies(webView, false)

        with(webView.settings) {
            javaScriptEnabled = true
            domStorageEnabled = true
            mediaPlaybackRequiresUserGesture = false
            allowFileAccess = false
            allowContentAccess = true
            mixedContentMode = WebSettings.MIXED_CONTENT_COMPATIBILITY_MODE
            if (!userAgentString.contains("IntelligenceAndroid/")) {
                userAgentString = userAgentString + USER_AGENT_SUFFIX
            }
            if (BuildConfig.BOTS_ONLY && !userAgentString.contains("IntelligenceBotsAndroid/")) {
                userAgentString = userAgentString + BOTS_USER_AGENT_SUFFIX
            }
        }

        webView.webChromeClient = object : WebChromeClient() {
            override fun onPermissionRequest(request: PermissionRequest) {
                activity.runOnUiThread {
                    val server = serverUrlProvider()
                    val originStr = request.origin?.toString()
                    val wantsAudio = request.resources.contains(PermissionRequest.RESOURCE_AUDIO_CAPTURE)
                    if (!wantsAudio || !UrlNormalizer.isSameOrigin(server, originStr)) {
                        request.deny()
                        return@runOnUiThread
                    }
                    val hasMic = ContextCompat.checkSelfPermission(
                        activity,
                        Manifest.permission.RECORD_AUDIO,
                    ) == PackageManager.PERMISSION_GRANTED
                    if (hasMic) {
                        request.grant(arrayOf(PermissionRequest.RESOURCE_AUDIO_CAPTURE))
                    } else {
                        pendingAudioRequest?.deny()
                        pendingAudioRequest = request
                        ActivityCompat.requestPermissions(
                            activity,
                            arrayOf(Manifest.permission.RECORD_AUDIO),
                            REQ_RECORD_AUDIO,
                        )
                    }
                }
            }

            override fun onPermissionRequestCanceled(request: PermissionRequest) {
                if (pendingAudioRequest == request) {
                    pendingAudioRequest = null
                }
            }

            override fun onShowFileChooser(
                webView: WebView,
                filePathCallback: ValueCallback<Array<Uri>>,
                fileChooserParams: FileChooserParams,
            ): Boolean {
                // Only one chooser at a time; release an earlier one so its input works again.
                pendingFileCallback?.onReceiveValue(null)
                pendingFileCallback = filePathCallback
                val types = FileTransfers.chooserMimeTypes(fileChooserParams.acceptTypes)
                val intent = Intent(Intent.ACTION_GET_CONTENT).apply {
                    addCategory(Intent.CATEGORY_OPENABLE)
                    type = FileTransfers.chooserIntentType(types)
                    if (types.size > 1) {
                        putExtra(Intent.EXTRA_MIME_TYPES, types.toTypedArray())
                    }
                    if (fileChooserParams.mode == FileChooserParams.MODE_OPEN_MULTIPLE) {
                        putExtra(Intent.EXTRA_ALLOW_MULTIPLE, true)
                    }
                }
                return try {
                    fileChooserLauncher.launch(intent)
                    true
                } catch (_: ActivityNotFoundException) {
                    // Returning false tells WebView to cancel the request itself.
                    pendingFileCallback = null
                    false
                }
            }
        }

        webView.setDownloadListener { url, userAgent, contentDisposition, mimeType, _ ->
            startDownload(webView, url, userAgent, contentDisposition, mimeType)
        }
        syncDownloadListener()
        syncHapticsListener()

        webView.webViewClient = object : WebViewClient() {
            override fun shouldOverrideUrlLoading(view: WebView, request: WebResourceRequest): Boolean {
                val target = request.url ?: return false
                val server = serverUrlProvider()
                if (UrlNormalizer.isSameOrigin(server, target.toString())) {
                    return false
                }
                return try {
                    activity.startActivity(Intent(Intent.ACTION_VIEW, target))
                    true
                } catch (_: Exception) {
                    false
                }
            }

            override fun doUpdateVisitedHistory(view: WebView, url: String?, isReload: Boolean) {
                super.doUpdateVisitedHistory(view, url, isReload)
                if (!url.isNullOrBlank()) {
                    onAddress(url)
                }
            }

            override fun onPageFinished(view: WebView, url: String?) {
                super.onPageFinished(view, url)
                CookieManager.getInstance().flush()
                if (!url.isNullOrBlank()) {
                    onUrlChanged(url)
                }
                val server = serverUrlProvider()
                if (server.isNotBlank()) {
                    val cookies = CookieManager.getInstance().getCookie(server).orEmpty()
                    if (cookies.contains("intelligence_session=")) {
                        NotificationStreamService.start(activity)
                    }
                }
            }
        }
    }

    fun onRequestPermissionsResult(requestCode: Int, grantResults: IntArray): Boolean {
        if (requestCode != REQ_RECORD_AUDIO) return false
        val req = pendingAudioRequest ?: return true
        pendingAudioRequest = null
        val granted = grantResults.isNotEmpty() && grantResults[0] == PackageManager.PERMISSION_GRANTED
        if (granted) {
            req.grant(arrayOf(PermissionRequest.RESOURCE_AUDIO_CAPTURE))
        } else {
            req.deny()
        }
        return true
    }

    private fun deliverChosenFiles(resultCode: Int, data: Intent?) {
        val callback = pendingFileCallback ?: return
        pendingFileCallback = null
        val clip = data?.clipData
        val multiple = if (clip == null) {
            emptyList()
        } else {
            (0 until clip.itemCount).mapNotNull { clip.getItemAt(it).uri }
        }
        val uris = FileTransfers.chosen(resultCode == Activity.RESULT_OK, data?.data, multiple)
        // Always answer, null on cancel: an unanswered callback leaves the file input dead.
        callback.onReceiveValue(uris?.toTypedArray())
    }

    private fun startDownload(
        webView: WebView,
        url: String,
        userAgent: String?,
        contentDisposition: String?,
        mimeType: String?,
    ) {
        val server = serverUrlProvider()
        when {
            url.startsWith("blob:") -> {
                if (!WebViewFeature.isFeatureSupported(WebViewFeature.WEB_MESSAGE_LISTENER)) {
                    toast("This WebView can't save the file. Update Android System WebView.")
                } else if (downloadListenerOrigin == null || downloadListenerOrigin != UrlNormalizer.originOf(server)) {
                    toast(CANT_SAVE_RELOAD)
                } else {
                    webView.evaluateJavascript(FileTransfers.blobFetchScript(url, DOWNLOAD_LISTENER)) { result ->
                        if (FileTransfers.scriptFoundNoListener(result)) toast(CANT_SAVE_RELOAD)
                    }
                }
            }
            UrlNormalizer.isSameOrigin(server, url) -> {
                val name = FileTransfers.safeFileName(URLUtil.guessFileName(url, contentDisposition, mimeType))
                val request = DownloadManager.Request(Uri.parse(url)).apply {
                    CookieManager.getInstance().getCookie(url)?.let { addRequestHeader("Cookie", it) }
                    if (!userAgent.isNullOrBlank()) addRequestHeader("User-Agent", userAgent)
                    if (!mimeType.isNullOrBlank()) setMimeType(mimeType)
                    setTitle(name)
                    setNotificationVisibility(DownloadManager.Request.VISIBILITY_VISIBLE_NOTIFY_COMPLETED)
                    setDestinationInExternalPublicDir(Environment.DIRECTORY_DOWNLOADS, name)
                }
                try {
                    activity.getSystemService(DownloadManager::class.java)?.enqueue(request)
                    toast("Downloading $name")
                } catch (_: Exception) {
                    toast("Couldn't download $name")
                }
            }
            url.startsWith("http://") || url.startsWith("https://") -> {
                try {
                    activity.startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(url)))
                } catch (_: ActivityNotFoundException) {
                    toast("No app can open this download")
                }
            }
        }
    }

    /**
     * Loads [url] in the configured WebView, first bringing the blob download and haptics listeners
     * in line with the current server origin. Use it for every load: listeners only reach pages
     * loaded after they are added, and the server can be set or changed in Settings at any time.
     */
    fun loadUrl(url: String) {
        syncDownloadListener()
        syncHapticsListener()
        webView?.loadUrl(url)
    }

    /**
     * Receives tactile cue names from the page and plays them through [View.performHapticFeedback].
     * Only the server's own origin, in the main frame, can post to it; unknown cue names are ignored.
     */
    private fun syncHapticsListener() {
        val view = webView ?: return
        if (!WebViewFeature.isFeatureSupported(WebViewFeature.WEB_MESSAGE_LISTENER)) return
        val wanted = UrlNormalizer.originOf(serverUrlProvider())
        val change = FileTransfers.listenerChange(hapticsListenerOrigin, wanted)
        if (change == FileTransfers.ListenerChange.REMOVE || change == FileTransfers.ListenerChange.REPLACE) {
            WebViewCompat.removeWebMessageListener(view, Haptics.LISTENER_NAME)
            hapticsListenerOrigin = null
        }
        if (wanted == null || (change != FileTransfers.ListenerChange.ADD && change != FileTransfers.ListenerChange.REPLACE)) {
            return
        }
        val player = Haptics.viewPlayer(view)
        WebViewCompat.addWebMessageListener(view, Haptics.LISTENER_NAME, setOf(wanted)) { _, message, sourceOrigin, isMainFrame, _ ->
            Haptics.handleMessage(
                serverUrl = serverUrlProvider(),
                sourceOrigin = sourceOrigin.toString(),
                isMainFrame = isMainFrame,
                raw = message.data,
                player = player,
            )
        }
        hapticsListenerOrigin = wanted
    }

    /**
     * Receives blob: downloads that [FileTransfers.blobFetchScript] reads in the page. Only the
     * server's own origin, in the main frame, can post to it.
     */
    private fun syncDownloadListener() {
        val view = webView ?: return
        if (!WebViewFeature.isFeatureSupported(WebViewFeature.WEB_MESSAGE_LISTENER)) return
        val wanted = UrlNormalizer.originOf(serverUrlProvider())
        val change = FileTransfers.listenerChange(downloadListenerOrigin, wanted)
        if (change == FileTransfers.ListenerChange.REMOVE || change == FileTransfers.ListenerChange.REPLACE) {
            WebViewCompat.removeWebMessageListener(view, DOWNLOAD_LISTENER)
            downloadListenerOrigin = null
        }
        if (wanted == null || (change != FileTransfers.ListenerChange.ADD && change != FileTransfers.ListenerChange.REPLACE)) {
            return
        }
        WebViewCompat.addWebMessageListener(view, DOWNLOAD_LISTENER, setOf(wanted)) { _, message, sourceOrigin, isMainFrame, _ ->
            if (!isMainFrame || !UrlNormalizer.isSameOrigin(serverUrlProvider(), sourceOrigin.toString())) {
                return@addWebMessageListener
            }
            val download = message.data?.let { FileTransfers.decodeBlobDownload(it) }
            if (download == null) {
                toast("Couldn't read the file to download")
                return@addWebMessageListener
            }
            saveExecutor.execute { saveToDownloads(download) }
        }
        downloadListenerOrigin = wanted
    }

    private fun saveToDownloads(download: FileTransfers.BlobDownload) {
        val resolver = activity.applicationContext.contentResolver
        val values = ContentValues().apply {
            put(MediaStore.MediaColumns.DISPLAY_NAME, download.name)
            put(MediaStore.MediaColumns.MIME_TYPE, download.mimeType)
            put(MediaStore.MediaColumns.IS_PENDING, 1)
        }
        val uri = try {
            resolver.insert(MediaStore.Downloads.EXTERNAL_CONTENT_URI, values)
        } catch (_: Exception) {
            null
        }
        if (uri == null) {
            toast("Couldn't save ${download.name}")
            return
        }
        try {
            resolver.openOutputStream(uri)?.use { it.write(download.bytes) }
                ?: throw IllegalStateException("no output stream")
            resolver.update(uri, ContentValues().apply { put(MediaStore.MediaColumns.IS_PENDING, 0) }, null, null)
            toast("Saved ${download.name} to Downloads")
        } catch (_: Exception) {
            resolver.delete(uri, null, null)
            toast("Couldn't save ${download.name}")
        }
    }

    private fun toast(text: String) {
        activity.runOnUiThread {
            Toast.makeText(activity.applicationContext, text, Toast.LENGTH_SHORT).show()
        }
    }

    fun destroy() {
        pendingAudioRequest?.deny()
        pendingAudioRequest = null
        pendingFileCallback?.onReceiveValue(null)
        pendingFileCallback = null
        downloadListenerOrigin = null
        hapticsListenerOrigin = null
        webView = null
    }
}
