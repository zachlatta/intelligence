package com.zachlatta.intelligence

import android.Manifest
import android.annotation.SuppressLint
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.webkit.CookieManager
import android.webkit.PermissionRequest
import android.webkit.WebChromeClient
import android.webkit.WebResourceRequest
import android.webkit.WebSettings
import android.webkit.WebView
import android.webkit.WebViewClient
import androidx.appcompat.app.AppCompatActivity
import androidx.core.app.ActivityCompat
import androidx.core.content.ContextCompat
import java.net.URI

/**
 * Shared WebView configuration for both MainActivity and BubbleActivity:
 * - Enables JS, DOM storage, and WebAudio/MediaStream for AssemblyAI microphone dictation
 * - Appends IntelligenceAndroid/1.0 to the User-Agent so the web UI skips duplicate Web Push prompts
 * - Bridges WebChromeClient.onPermissionRequest(RESOURCE_AUDIO_CAPTURE) to Android RECORD_AUDIO permission
 * - Keeps same-origin navigation inside the WebView and wakes NotificationStreamService once signed in
 */
class WebViewConfigurator(
    private val activity: AppCompatActivity,
    private val serverUrlProvider: () -> String,
    private val onUrlChanged: (String) -> Unit = {},
) {
    private var pendingAudioRequest: PermissionRequest? = null

    companion object {
        const val REQ_RECORD_AUDIO = 4102
        const val USER_AGENT_SUFFIX = " IntelligenceAndroid/1.0"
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
                    val wantsAudio = request.resources.contains(PermissionRequest.RESOURCE_AUDIO_CAPTURE)
                    if (!wantsAudio) {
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
        }

        webView.webViewClient = object : WebViewClient() {
            override fun shouldOverrideUrlLoading(view: WebView, request: WebResourceRequest): Boolean {
                val target = request.url ?: return false
                val server = serverUrlProvider()
                if (isSameOrigin(server, target.toString())) {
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

    fun destroy() {
        pendingAudioRequest?.deny()
        pendingAudioRequest = null
    }

    private fun isSameOrigin(serverUrl: String, candidateUrl: String): Boolean {
        if (serverUrl.isBlank()) return true
        return try {
            val s = URI(serverUrl)
            val c = URI(candidateUrl)
            s.scheme.equals(c.scheme, ignoreCase = true) &&
                s.host.equals(c.host, ignoreCase = true) &&
                effectivePort(s) == effectivePort(c)
        } catch (_: Exception) {
            false
        }
    }

    private fun effectivePort(u: URI): Int {
        if (u.port != -1) return u.port
        return if (u.scheme.equals("https", ignoreCase = true)) 443 else 80
    }
}
