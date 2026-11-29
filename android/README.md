# Intelligence Android App

Minimal native Kotlin Android wrapper for Intelligence that adds **Android Bubbles** for Grimm chats (`/grimm/<id>`) and standalone workflow asks (`/workflow-runs/<id>`), while keeping full WebView microphone dictation working.

## How it works

- **WebView**: `MainActivity` loads your Intelligence server in an Android WebView with `RECORD_AUDIO` bridged to `WebChromeClient.onPermissionRequest` (`RESOURCE_AUDIO_CAPTURE`) so AssemblyAI dictation works in both the main window and inside chat bubbles.
- **Files**: `<input type="file">` opens the system picker (photos and files, honouring `accept` and `multiple`), and `<a download>` links save to Downloads, including the `blob:` links in the Grimm file viewer.
- **Background SSE stream (no Firebase)**: Once signed in, `NotificationStreamService` runs as a `remoteMessaging` foreground service and connects to `GET /api/notifications/stream` using the WebView's `intelligence_session` cookie, with `Last-Event-ID` resume and exponential backoff.
- **Android Bubbles**: Each incoming conversation event publishes a long-lived dynamic shortcut (`ShortcutManagerCompat`), builds a `MessagingStyle` notification with `NotificationCompat.BubbleMetadata`, and opens that specific chat (`/grimm/<id>` or `/workflow-runs/<id>`) in a resizeable `BubbleActivity` (`allowEmbedded="true"`, `resizeableActivity="true"`, `documentLaunchMode="always"`).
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
