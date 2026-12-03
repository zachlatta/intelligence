# Intelligence Android App

Minimal native Kotlin Android wrapper for Intelligence: a full-screen WebView with microphone dictation, file uploads and downloads, and standard notifications for Grimm chats (`/grimm/<id>`) and standalone workflow asks (`/workflow-runs/<id>`).

## How it works

- **WebView**: `MainActivity` loads your Intelligence server in an Android WebView with `RECORD_AUDIO` bridged to `WebChromeClient.onPermissionRequest` (`RESOURCE_AUDIO_CAPTURE`) so AssemblyAI dictation works. Long-press the launcher icon for **Settings** (server URL, permissions, stream reconnect).
- **Files**: `<input type="file">` opens the system picker (photos and files, honouring `accept` and `multiple`), and `<a download>` links save to Downloads, including the `blob:` links in the Grimm file viewer.
- **Background SSE stream (no Firebase)**: Once signed in, `NotificationStreamService` runs as a `remoteMessaging` foreground service and connects to `GET /api/notifications/stream` using the WebView's `intelligence_session` cookie, with `Last-Event-ID` resume and exponential backoff.
- **Notifications**: Each incoming event becomes a standard notification on the `Grimm Chats & Workflow Asks` channel, one per conversation (`ConversationNotifier`). Tapping it opens that chat (`/grimm/<id>` or `/workflow-runs/<id>`) in `MainActivity`. No notification is shown for a chat already on screen. A notice with buttons (Retry on a workflow run that failed before any agent started) shows them; tapping Retry opens the app, which POSTs the run's retry route (`/api/workflow-runs/<id>/retry`) with the WebView's session cookie and opens the new run, or the failed run if the retry was refused.
- **No duplicate notifications**: While the Android app's SSE stream is connected with `suppressPhoneWebPush=true`, the server suppresses Android browser Web Push subscriptions for the same account while leaving desktop and iPhone Web Push untouched. If the app disconnects, Android browser Web Push resumes automatically.

## Build

Requires JDK 17 and an Android SDK (`ANDROID_HOME`) with platform 36.

```sh
cd android
./gradlew --no-daemon testDebugUnitTest assembleDebug
```

Debug builds use Android's local debug keystore (`~/.android/debug.keystore`) and never commit signing keys or server URLs. Optional release signing reads `INTELLIGENCE_KEYSTORE_PATH`, `INTELLIGENCE_KEYSTORE_PASSWORD`, `INTELLIGENCE_KEY_ALIAS`, and `INTELLIGENCE_KEY_PASSWORD` from the environment.

To keep build outputs outside `android/` (for example in `.factory-scratch/`):

```sh
./gradlew -p android --no-daemon \
  --project-cache-dir .factory-scratch/gradle-cache \
  -PbuildRoot=../.factory-scratch/android-build \
  testDebugUnitTest assembleDebug
```

The debug APK is `app/build/outputs/apk/debug/app-debug.apk` (or
`.factory-scratch/android-build/app/outputs/apk/debug/app-debug.apk` with `-PbuildRoot` above).
Install over an existing debug build with `adb install -r` or, on the phone, `pm install -r`.
