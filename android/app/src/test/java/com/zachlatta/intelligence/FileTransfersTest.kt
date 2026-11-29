package com.zachlatta.intelligence

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class FileTransfersTest {

    @Test
    fun chooserMimeTypesKeepsRealTypesAndDropsBlanksAndExtensions() {
        assertEquals(emptyList<String>(), FileTransfers.chooserMimeTypes(null))
        assertEquals(emptyList<String>(), FileTransfers.chooserMimeTypes(arrayOf("")))
        assertEquals(emptyList<String>(), FileTransfers.chooserMimeTypes(arrayOf("  ", "*/*")))
        assertEquals(
            listOf("image/*", "application/pdf"),
            FileTransfers.chooserMimeTypes(arrayOf("image/*, application/pdf", ".pdf", "image/*")),
        )
    }

    @Test
    fun chooserIntentTypeIsTheOnlyTypeOrAnything() {
        assertEquals("*/*", FileTransfers.chooserIntentType(emptyList()))
        assertEquals("image/*", FileTransfers.chooserIntentType(listOf("image/*")))
        assertEquals("*/*", FileTransfers.chooserIntentType(listOf("image/*", "video/*")))
    }

    @Test
    fun chosenUrisCoversCancelSingleAndMultiple() {
        // Cancel: null tells WebView the chooser closed, so the next tap opens it again.
        assertNull(FileTransfers.chosen(resultOk = false, single = "a", multiple = listOf("b")))
        assertNull(FileTransfers.chosen(resultOk = true, single = null, multiple = emptyList<String>()))
        assertEquals(listOf("a"), FileTransfers.chosen(resultOk = true, single = "a", multiple = emptyList()))
        // Multiple selections arrive in clipData; prefer them over data.
        assertEquals(listOf("b", "c"), FileTransfers.chosen(resultOk = true, single = "a", multiple = listOf("b", "c")))
        assertEquals(listOf("b"), FileTransfers.chosen(resultOk = true, single = null, multiple = listOf("b")))
    }

    @Test
    fun safeFileNameStripsPathsAndControlCharacters() {
        assertEquals("report.pdf", FileTransfers.safeFileName("report.pdf"))
        assertEquals("passwd", FileTransfers.safeFileName("../../etc/passwd"))
        assertEquals("a_b.txt", FileTransfers.safeFileName("a\u0000b.txt"))
        assertEquals("notes.md", FileTransfers.safeFileName("C:\\Users\\x\\notes.md"))
        assertEquals("download", FileTransfers.safeFileName(""))
        assertEquals("download", FileTransfers.safeFileName(null))
        assertEquals("download", FileTransfers.safeFileName(".."))
        assertTrue(FileTransfers.safeFileName("x".repeat(500) + ".txt").length <= 120)
        assertTrue(FileTransfers.safeFileName("x".repeat(500) + ".txt").endsWith(".txt"))
    }

    @Test
    fun decodeBlobDownloadParsesBridgeMessage() {
        val ok = FileTransfers.decodeBlobDownload("""{"name":"a.txt","type":"text/plain","data":"aGk="}""")
        assertEquals("a.txt", ok!!.name)
        assertEquals("text/plain", ok.mimeType)
        assertArrayEquals("hi".toByteArray(), ok.bytes)

        val noType = FileTransfers.decodeBlobDownload("""{"name":"","type":"","data":""}""")
        assertEquals("download", noType!!.name)
        assertEquals("application/octet-stream", noType.mimeType)

        assertNull(FileTransfers.decodeBlobDownload("""{"error":"TypeError"}"""))
        assertNull(FileTransfers.decodeBlobDownload("""{"name":"a","data":"%%%"}"""))
        assertNull(FileTransfers.decodeBlobDownload("not json"))
    }

    @Test
    fun blobFetchScriptQuotesTheUrl() {
        val js = FileTransfers.blobFetchScript("blob:https://x/1\"');alert(1)//", "IntelligenceDownloads")
        assertTrue(js.contains("\"blob:https://x/1\\\"');alert(1)//\""))
        assertTrue(js.contains("IntelligenceDownloads.postMessage"))
    }

    @Test
    fun blobFetchScriptReportsAMissingListenerInsteadOfFailingSilently() {
        val js = FileTransfers.blobFetchScript("blob:https://x/1", "IntelligenceDownloads")
        assertTrue(js.contains("typeof IntelligenceDownloads"))
        assertTrue(js.contains(FileTransfers.SCRIPT_NO_LISTENER))
        assertTrue(js.contains(FileTransfers.SCRIPT_STARTED))
        assertTrue(FileTransfers.scriptFoundNoListener("\"${FileTransfers.SCRIPT_NO_LISTENER}\""))
        assertFalse(FileTransfers.scriptFoundNoListener("\"${FileTransfers.SCRIPT_STARTED}\""))
        assertFalse(FileTransfers.scriptFoundNoListener(null))
    }

    @Test
    fun downloadListenerFollowsTheServerOrigin() {
        val a = "https://a.example.com"
        val b = "https://b.example.com:8443"
        // First launch: no server yet, nothing to register.
        assertEquals(FileTransfers.ListenerChange.NONE, FileTransfers.listenerChange(registered = null, wanted = null))
        // Server set later in Settings: register before the page loads.
        assertEquals(FileTransfers.ListenerChange.ADD, FileTransfers.listenerChange(registered = null, wanted = a))
        assertEquals(FileTransfers.ListenerChange.NONE, FileTransfers.listenerChange(registered = a, wanted = a))
        // Server changed: swap the origin rule.
        assertEquals(FileTransfers.ListenerChange.REPLACE, FileTransfers.listenerChange(registered = a, wanted = b))
        // Server cleared: stop accepting the old origin.
        assertEquals(FileTransfers.ListenerChange.REMOVE, FileTransfers.listenerChange(registered = a, wanted = null))
    }

    @Test
    fun testNotificationsStayOutOfTheLauncher() {
        assertTrue(BubbleNotificationManager.excludeFromLauncher("test"))
        assertFalse(BubbleNotificationManager.excludeFromLauncher("grimm_reply"))
        assertFalse(BubbleNotificationManager.excludeFromLauncher(""))
    }

    @Test
    fun originOfDropsPathAndDefaultPorts() {
        assertEquals("https://intelligence.example.com", UrlNormalizer.originOf("https://intelligence.example.com/grimm/1"))
        assertEquals("https://intelligence.example.com:8443", UrlNormalizer.originOf("https://intelligence.example.com:8443/"))
        assertEquals("http://localhost:8080", UrlNormalizer.originOf("http://localhost:8080"))
        assertNull(UrlNormalizer.originOf(""))
        assertNull(UrlNormalizer.originOf("ftp://x"))
    }
}
