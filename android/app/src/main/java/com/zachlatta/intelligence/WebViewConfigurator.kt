package com.zachlatta.intelligence

import android.Manifest
import android.annotation.SuppressLint
import android.app.Activity
import android.app.DownloadManager
import android.content.ActivityNotFoundException
import android.content.ContentValues
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.Bitmap
import android.net.Uri
import android.os.Environment
import android.os.SystemClock
import android.provider.MediaStore
import android.view.KeyEvent
import android.view.MotionEvent
import android.view.ViewConfiguration
import android.webkit.CookieManager
import android.webkit.PermissionRequest
import android.webkit.RenderProcessGoneDetail
import android.webkit.URLUtil
import android.webkit.ValueCallback
import android.webkit.WebChromeClient
import android.webkit.WebResourceError
import android.webkit.WebResourceRequest
import android.webkit.WebResourceResponse
import android.webkit.WebSettings
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.Toast
import androidx.activity.result.contract.ActivityResultContracts
import androidx.appcompat.app.AppCompatActivity
import androidx.core.app.ActivityCompat
import androidx.core.content.ContextCompat
import androidx.webkit.ScriptHandler
import androidx.webkit.WebViewCompat
import androidx.webkit.WebViewFeature
import java.util.concurrent.Executors

/**
 * Shared WebView configuration for MainActivity:
 * - Enables JS, DOM storage, and WebAudio/MediaStream for AssemblyAI microphone dictation
 * - Appends IntelligenceAndroid/1.0 to the User-Agent so the web UI skips duplicate Web Push prompts
 * - Bridges WebChromeClient.onPermissionRequest(RESOURCE_AUDIO_CAPTURE) to Android RECORD_AUDIO permission
 * - Keeps same-origin navigation, and PDW's sign-in page ([PDWSignIn]), inside the WebView and wakes NotificationStreamService once signed in
 * - Opens the system picker for <input type="file"> (photos and files, single or multiple)
 * - Covers a page of the server that cannot be loaded with [RestartScreen]
 * - Saves <a download> links: same-origin URLs through DownloadManager, blob: URLs by reading them in the page and writing them to Downloads
 *
 * Construct it in onCreate: it registers an activity result launcher, which must happen before
 * the activity is STARTED.
 */
class WebViewConfigurator(
    private val activity: AppCompatActivity,
    private val serverUrlProvider: () -> String,
    private val openExternalInNewTask: Boolean = false,
    private val startPath: String = BuildConfig.START_PATH,
    private val onUrlChanged: (String) -> Unit = {},
    /** Each address the page goes to, those it goes to without loading (one bot to another) included. */
    private val onAddress: (String) -> Unit = {},
    private val onRenderProcessDied: () -> Unit = {},
    /** A person's own move to another page, by a tap or key in the page at that uptime in ms. */
    private val onSelection: (PageSelection, Long) -> Unit = { _, _ -> },
    /** A finger went down on the page, at that uptime in ms. */
    private val onTouch: (Long) -> Unit = {},
) {
    private var pendingAudioRequest: PermissionRequest? = null
    private var pendingFileCallback: ValueCallback<Array<Uri>>? = null
    private var webView: WebView? = null

    /** The origin each registered page message listener accepts, by listener name. */
    private val listenerOrigins = mutableMapOf<String, String>()
    /** The origin whose sign-in page stays in this window, once a page of [signInServer] has named it. */
    private var signInOrigin: String? = null
        get() = field.takeIf { signInServer != null && signInServer == UrlNormalizer.originOf(serverUrlProvider()) }
    private var signInServer: String? = null
    private var selectionScript: ScriptHandler? = null
    private var inputs: PersonInputs? = null
    private var restart: RestartScreen? = null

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

        /**
         * Whether the page at [page] may use the cookies of the frames in it: only in the Bots app, and only
         * on the server it is set to. A review panel there is in a frame that has no origin, so the browser
         * counts its cookie as another site's.
         */
        internal fun acceptsPanelCookies(botsOnly: Boolean, server: String, page: String?): Boolean =
            botsOnly && UrlNormalizer.isSameOrigin(server, page)
    }

    @SuppressLint("SetJavaScriptEnabled", "ClickableViewAccessibility") // the touch is only noted
    fun configure(webView: WebView) {
        this.webView = webView
        webView.setBackgroundColor(ContextCompat.getColor(activity, R.color.intelligence_surface))
        val cm = CookieManager.getInstance()
        cm.setAcceptCookie(true)
        syncPanelCookies(webView, webView.url)

        val inputs = PersonInputs(ViewConfiguration.get(activity).scaledTouchSlop).also { this.inputs = it }
        webView.setOnTouchListener { view, event ->
            inputs.onTouch(event, view.width)
            if (event.actionMasked == MotionEvent.ACTION_DOWN) onTouch(event.eventTime)
            false
        }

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
        syncSignInListener()
        syncSelections()

        restart = RestartScreen(
            activity = activity,
            webView = webView,
            server = serverUrlProvider,
            goBack = { activity.onBackPressedDispatcher.onBackPressed() },
            openStart = { loadUrl(UrlNormalizer.startUrl(serverUrlProvider(), startPath)) },
        )

        webView.webViewClient = object : WebViewClient() {
            // Where a WebView tells of its keys: it does not hand them to a View's key listener.
            override fun shouldOverrideKeyEvent(view: WebView, event: KeyEvent): Boolean {
                inputs.onKey(event)
                return false
            }

            override fun shouldOverrideUrlLoading(view: WebView, request: WebResourceRequest): Boolean {
                val target = request.url ?: return false
                val server = serverUrlProvider()
                if (UrlNormalizer.isSameOrigin(server, target.toString())) {
                    if (request.isForMainFrame) restart?.pageGoesTo(target.toString(), request.isRedirect)
                    return false
                }
                if (PDWSignIn.staysHere(signInOrigin, target.toString(), request.isForMainFrame)) return false
                return try {
                    val viewIntent = Intent(Intent.ACTION_VIEW, target).apply {
                        if (openExternalInNewTask) {
                            addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                        }
                    }
                    activity.startActivity(viewIntent)
                    true
                } catch (_: Exception) {
                    false
                }
            }

            override fun onReceivedHttpError(view: WebView, request: WebResourceRequest, response: WebResourceResponse) {
                val asked = requestOf(request)
                RestartPolicy.answered(serverUrlProvider(), asked, response.statusCode, response.responseHeaders)
                    ?.let { restart?.failed(it, asked) }
            }

            override fun onReceivedError(view: WebView, request: WebResourceRequest, error: WebResourceError) {
                loadFailed(request, error.errorCode, error.description?.toString())
            }

            override fun onPageCommitVisible(view: WebView, url: String?) {
                restart?.visible(url)
            }

            override fun onRenderProcessGone(view: WebView, detail: RenderProcessGoneDetail): Boolean {
                // Returning true prevents Android from killing the entire app process (and the
                // background NotificationStreamService) if a WebView renderer is reclaimed under
                // memory pressure when several bubbles are open.
                activity.runOnUiThread { onRenderProcessDied() }
                return true
            }

            override fun doUpdateVisitedHistory(view: WebView, url: String?, isReload: Boolean) {
                super.doUpdateVisitedHistory(view, url, isReload)
                syncPanelCookies(view, url)
                if (!url.isNullOrBlank()) {
                    restart?.arrived(url)
                    onAddress(url)
                }
            }

            override fun onPageStarted(view: WebView, url: String?, favicon: Bitmap?) {
                super.onPageStarted(view, url, favicon)
                syncPanelCookies(view, url)
            }

            override fun onPageFinished(view: WebView, url: String?) {
                super.onPageFinished(view, url)
                syncPanelCookies(view, url)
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
                restart?.finished(url)
            }
        }
    }

    internal fun loadFailed(request: WebResourceRequest, code: Int, description: String?) {
        val asked = requestOf(request)
        RestartPolicy.unanswered(serverUrlProvider(), asked, code, description)?.let { restart?.failed(it, asked) }
    }

    private fun requestOf(request: WebResourceRequest) =
        RestartPolicy.Request(request.url?.toString().orEmpty(), request.isForMainFrame, request.method.orEmpty())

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
        restart?.becameDownload()
        val server = serverUrlProvider()
        when {
            url.startsWith("blob:") -> {
                if (!WebViewFeature.isFeatureSupported(WebViewFeature.WEB_MESSAGE_LISTENER)) {
                    toast("This WebView can't save the file. Update Android System WebView.")
                } else if (listenerOrigins[DOWNLOAD_LISTENER] == null || listenerOrigins[DOWNLOAD_LISTENER] != UrlNormalizer.originOf(server)) {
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

    /** See [RestartScreen.pageIsAway]. */
    val pageIsAway: Boolean get() = restart?.pageIsAway == true

    /** Goes to the page before. Use it for every way back, as [loadUrl] for every load. */
    fun goBack() {
        val view = webView ?: return
        val pages = view.copyBackForwardList()
        restart?.leaving(pages.getItemAtIndex(pages.currentIndex - 1)?.url ?: view.url.orEmpty()) {
            view.stopLoading() // or the WebView counts from the page it is on the way to
            view.goBack()
        }
        view.goBack()
    }

    /**
     * Loads [url] in the configured WebView, first bringing the blob download and haptics listeners
     * in line with the current server origin. Use it for every load: listeners only reach pages
     * loaded after they are added, and the server can be set or changed in Settings at any time.
     */
    fun loadUrl(url: String) {
        restart?.leaving(url) { webView?.loadUrl(url) }
        syncDownloadListener()
        syncHapticsListener()
        syncSignInListener()
        syncSelections()
        webView?.let { syncPanelCookies(it, url) }
        webView?.loadUrl(url)
    }

    /**
     * See [acceptsPanelCookies]. Called for every page the WebView goes to. As it leaves the server for
     * another site, the switch can come after that page has begun to load. What protects that case is the
     * panel itself: it checks the pages that frame it (location.ancestorOrigins) before it lets anyone decide.
     */
    private fun syncPanelCookies(view: WebView, page: String?) {
        CookieManager.getInstance().setAcceptThirdPartyCookies(view, acceptsPanelCookies(BuildConfig.BOTS_ONLY, serverUrlProvider(), page))
    }

    /**
     * Lets the server's own origin post to [name] in the page, following the origin when the server
     * changes. [onMessage] checks the frame and origin of each message itself.
     */
    private fun syncListener(name: String, onMessage: (data: String?, sourceOrigin: String, isMainFrame: Boolean, reply: (String) -> Unit) -> Unit) {
        val view = webView ?: return
        if (!WebViewFeature.isFeatureSupported(WebViewFeature.WEB_MESSAGE_LISTENER)) return
        val wanted = UrlNormalizer.originOf(serverUrlProvider())
        val change = FileTransfers.listenerChange(listenerOrigins[name], wanted)
        if (change == FileTransfers.ListenerChange.REMOVE || change == FileTransfers.ListenerChange.REPLACE) {
            WebViewCompat.removeWebMessageListener(view, name)
            listenerOrigins.remove(name)
        }
        if (wanted == null || (change != FileTransfers.ListenerChange.ADD && change != FileTransfers.ListenerChange.REPLACE)) {
            return
        }
        WebViewCompat.addWebMessageListener(view, name, setOf(wanted)) { _, message, sourceOrigin, isMainFrame, replyProxy ->
            onMessage(message.data, sourceOrigin.toString(), isMainFrame) { replyProxy.postMessage(it) }
        }
        listenerOrigins[name] = wanted
    }

    /** Receives tactile cue names from the page and plays them; see [Haptics.handleMessage] for what is ignored. */
    private fun syncHapticsListener() {
        val player = Haptics.viewPlayer(webView ?: return)
        syncListener(Haptics.LISTENER_NAME) { data, sourceOrigin, isMainFrame, _ ->
            Haptics.handleMessage(serverUrlProvider(), sourceOrigin, isMainFrame, data, player)
        }
    }

    /** Learns which site's sign-in page is to stay in this window; see [PDWSignIn]. */
    private fun syncSignInListener() = syncListener(PDWSignIn.LISTENER_NAME) { data, sourceOrigin, isMainFrame, reply ->
        reply(receiveSignIn(data, sourceOrigin, isMainFrame))
    }

    /** What the page hears back: the origin it named, or nothing when that is not taken. */
    internal fun receiveSignIn(data: String?, sourceOrigin: String, isMainFrame: Boolean): String {
        val origin = PDWSignIn.originFrom(serverUrlProvider(), sourceOrigin, isMainFrame, data) ?: return ""
        signInOrigin = origin
        signInServer = UrlNormalizer.originOf(serverUrlProvider())
        return origin
    }

    /** Learns what a person chooses in the page; see [PageSelections]. */
    private fun syncSelections() {
        val view = webView ?: return
        if (!WebViewFeature.isFeatureSupported(WebViewFeature.DOCUMENT_START_SCRIPT)) return
        val before = listenerOrigins[PageSelections.LISTENER_NAME]
        syncListener(PageSelections.LISTENER_NAME) { data, sourceOrigin, isMainFrame, _ -> receiveSelection(data, sourceOrigin, isMainFrame) }
        val origin = listenerOrigins[PageSelections.LISTENER_NAME]
        if (origin == before) return
        selectionScript?.remove()
        selectionScript = origin?.let { WebViewCompat.addDocumentStartJavaScript(view, PageSelections.SCRIPT, setOf(it)) }
    }

    internal fun receiveSelection(data: String?, sourceOrigin: String, isMainFrame: Boolean) {
        val selection = PageSelections.parse(serverUrlProvider(), sourceOrigin, isMainFrame, data) ?: return
        val now = SystemClock.uptimeMillis()
        val at = inputs?.take(selection.input, selection.doneAt(now, System.currentTimeMillis()), now) ?: return
        onSelection(selection, at)
    }

    /**
     * Receives blob: downloads that [FileTransfers.blobFetchScript] reads in the page. Only the
     * server's own origin, in the main frame, can post to it.
     */
    private fun syncDownloadListener() = syncListener(DOWNLOAD_LISTENER) { data, sourceOrigin, isMainFrame, _ ->
        if (!isMainFrame || !UrlNormalizer.isSameOrigin(serverUrlProvider(), sourceOrigin)) return@syncListener
        val download = data?.let { FileTransfers.decodeBlobDownload(it) }
        if (download == null) {
            toast("Couldn't read the file to download")
            return@syncListener
        }
        saveExecutor.execute { saveToDownloads(download) }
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
        restart?.detach()
        restart = null
        pendingAudioRequest?.deny()
        pendingAudioRequest = null
        pendingFileCallback?.onReceiveValue(null)
        pendingFileCallback = null
        listenerOrigins.clear()
        selectionScript = null
        webView = null
    }
}
