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
 * Shared WebView configuration for both MainActivity and BubbleActivity:
 * - Enables JS, DOM storage, and WebAudio/MediaStream for AssemblyAI microphone dictation
 * - Appends IntelligenceAndroid/1.0 to the User-Agent so the web UI skips duplicate Web Push prompts
 * - Bridges WebChromeClient.onPermissionRequest(RESOURCE_AUDIO_CAPTURE) to Android RECORD_AUDIO permission
 * - Keeps same-origin navigation inside the WebView and wakes NotificationStreamService once signed in
 * - Opens the system picker for <input type="file"> (photos and files, single or multiple)
 * - Saves <a download> links: same-origin URLs through DownloadManager, blob: URLs (the Grimm
 *   file viewer) by reading them in the page and writing them to Downloads
 *
 * Construct it in onCreate: it registers an activity result launcher, which must happen before
 * the activity is STARTED.
 */
class WebViewConfigurator(
    private val activity: AppCompatActivity,
    private val serverUrlProvider: () -> String,
    private val onUrlChanged: (String) -> Unit = {},
) {
    private var pendingAudioRequest: PermissionRequest? = null
    private var pendingFileCallback: ValueCallback<Array<Uri>>? = null

    private val fileChooserLauncher = activity.registerForActivityResult(
        ActivityResultContracts.StartActivityForResult(),
    ) { result -> deliverChosenFiles(result.resultCode, result.data) }

    companion object {
        const val REQ_RECORD_AUDIO = 4102
        const val USER_AGENT_SUFFIX = " IntelligenceAndroid/1.0"
        private const val DOWNLOAD_LISTENER = "IntelligenceDownloads"
        private val saveExecutor = Executors.newSingleThreadExecutor()
    }

    @SuppressLint("SetJavaScriptEnabled")
    fun configure(webView: WebView) {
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
        registerBlobDownloadListener(webView)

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
                if (WebViewFeature.isFeatureSupported(WebViewFeature.WEB_MESSAGE_LISTENER)) {
                    webView.evaluateJavascript(FileTransfers.blobFetchScript(url, DOWNLOAD_LISTENER), null)
                } else {
                    toast("This WebView can't save the file. Update Android System WebView.")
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
     * Receives blob: downloads that [FileTransfers.blobFetchScript] reads in the page. Only the
     * server's own origin, in the main frame, can post to it.
     */
    private fun registerBlobDownloadListener(webView: WebView) {
        if (!WebViewFeature.isFeatureSupported(WebViewFeature.WEB_MESSAGE_LISTENER)) return
        val origin = UrlNormalizer.originOf(serverUrlProvider()) ?: return
        WebViewCompat.addWebMessageListener(webView, DOWNLOAD_LISTENER, setOf(origin)) { _, message, sourceOrigin, isMainFrame, _ ->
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
    }
}
