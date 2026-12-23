# Intelligence Android App

Minimal native Kotlin Android wrapper for Intelligence: a full-screen, edge-to-edge WebView with microphone dictation, file uploads and downloads, and background SSE notifications.

## Product flavors

Two `surface` product flavors can be installed side-by-side on the same device:

- **`full`** (`com.zachlatta.intelligence`, app name **Intelligence**): opens the full Intelligence app (`/`), notifies on all events (workflow asks, bot replies/alerts, etc.), and defaults to suppressing Android browser Web Push while connected.
- **`bots`** (`com.zachlatta.intelligence.bots`, app name **Bots**): dedicated full-screen app for `/bots` with its own launcher icon, canvas-matched light/dark launch surface (`#FFFFFF` / `#070809`), SSE notifications for bot replies/alerts (`bot_alert`, `bot_reply`, `bot_routine_paused`, or `/bots` URLs) plus owner workflow asks and failures (`workflow_ask`, `workflow_failed`), a separate `Urgent Alerts` channel for urgent notices, and browser Web Push suppression off by default.

## How it works

- **WebView**: `MainActivity` loads your Intelligence server in an Android WebView with `RECORD_AUDIO` bridged to `WebChromeClient.onPermissionRequest` (`RESOURCE_AUDIO_CAPTURE`) so AssemblyAI dictation works. Long-press the launcher icon for **Settings** (server URL, permissions, stream reconnect).
- **Files**: `<input type="file">` opens the system picker (photos and files, honouring `accept` and `multiple`), and `<a download>` links save to Downloads, including `blob:` links.
- **Haptics**: `WebViewConfigurator` registers a same-origin, main-frame-only `WebMessageListener` (`IntelligenceHaptics`) backed by `Haptics.kt`. The `/bots` UI posts a cue name from a fixed list (`tick`, `confirm`, `reject`, `long_press`); unknown names, foreign origins, and iframes (including MCP App cards) are ignored. Cues map to `HapticFeedbackConstants` by SDK level (`SEGMENT_TICK` on Android 14+ / `CLOCK_TICK` on Android 11–13 for `tick`; `CONFIRM`, `REJECT`, `LONG_PRESS`) and play through `View.performHapticFeedback`, which honours the system touch-feedback setting (`haptic_feedback_enabled`) and requires no `VIBRATE` permission.
- **Background SSE stream (no Firebase)**: Once signed in, `NotificationStreamService` runs as a `remoteMessaging` foreground service and connects to `GET /api/notifications/stream` using the WebView's `intelligence_session` cookie, with `Last-Event-ID` resume and exponential backoff.
- **After a reboot or an app update**: Both stop the service, so `BootReceiver` starts it again on `BOOT_COMPLETED` and `MY_PACKAGE_REPLACED`, in both flavors, without anyone opening the app. It does nothing if no server URL is saved, and logs a start that Android refuses instead of crashing. The version being installed is the one that handles the update, so updating to version 3 (1.2) or later restarts the service. An app that was force-stopped, or never opened, stays off until it is opened: Android sends it no broadcast.
- **Notifications**: Each incoming event becomes a standard Android notification, one per conversation (`ConversationNotifier`). Tapping it opens that run (`/workflow-runs/<id>`) or bot chat (`/bots/<slug>`) in `MainActivity`. No notification is shown for a conversation already on screen. A notice with buttons (Retry on a workflow run that failed before any agent started) shows them; tapping Retry opens the app, which POSTs the run's retry route (`/api/workflow-runs/<id>/retry`) with the WebView's session cookie and opens the new run, or the failed run if the retry was refused.
- **No duplicate notifications**: While an Android app's SSE stream is connected with `suppressPhoneWebPush=true`, the server suppresses Android browser Web Push subscriptions for the same account while leaving desktop and iPhone Web Push untouched. If the app disconnects, Android browser Web Push resumes automatically.

## Build

Requires JDK 17 and an Android SDK (`ANDROID_HOME`) with platform 36.

Build and test both flavors:

```sh
cd android
./gradlew --no-daemon testDebugUnitTest assembleDebug
```

Or build a single flavor:

```sh
cd android
./gradlew --no-daemon assembleFullDebug
./gradlew --no-daemon assembleBotsDebug
```

Debug builds use Android's local debug keystore (`~/.android/debug.keystore`) and never commit signing keys or server URLs. Optional release signing reads `INTELLIGENCE_KEYSTORE_PATH`, `INTELLIGENCE_KEYSTORE_PASSWORD`, `INTELLIGENCE_KEY_ALIAS`, and `INTELLIGENCE_KEY_PASSWORD` from the environment.

To keep build outputs outside `android/` (for example in `.factory-scratch/`):

```sh
./gradlew -p android --no-daemon \
  --project-cache-dir .factory-scratch/gradle-cache \
  -PbuildRoot=../.factory-scratch/android-build \
  testDebugUnitTest assembleDebug
```

The debug APKs are:

- **Full (`com.zachlatta.intelligence`)**:
  - `app/build/outputs/apk/full/debug/app-full-debug.apk`
  - or `.factory-scratch/android-build/app/outputs/apk/full/debug/app-full-debug.apk` with `-PbuildRoot`
- **Bots (`com.zachlatta.intelligence.bots`)**:
  - `app/build/outputs/apk/bots/debug/app-bots-debug.apk`
  - or `.factory-scratch/android-build/app/outputs/apk/bots/debug/app-bots-debug.apk` with `-PbuildRoot`

Install either or both side-by-side over an existing debug build:

```sh
adb install -r app/build/outputs/apk/full/debug/app-full-debug.apk
adb install -r app/build/outputs/apk/bots/debug/app-bots-debug.apk
```

Or directly on the phone:

```sh
pm install -r /path/to/app-full-debug.apk
pm install -r /path/to/app-bots-debug.apk
```
