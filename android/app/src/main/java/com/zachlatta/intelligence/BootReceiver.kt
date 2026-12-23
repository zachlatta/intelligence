package com.zachlatta.intelligence

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.util.Log

/**
 * Handles system lifecycle broadcasts that affect background delivery and quiet-hours alarms:
 * - [Intent.ACTION_BOOT_COMPLETED] and [Intent.ACTION_MY_PACKAGE_REPLACED]: restores waiting unread
 *   notices silently, re-schedules overnight 8 AM alarms, cleans up legacy channels, and restarts
 *   [NotificationStreamService] (catching refused starts cleanly).
 * - [Intent.ACTION_TIMEZONE_CHANGED] and [Intent.ACTION_TIME_CHANGED]: recalculates the overnight
 *   wake alarm (or fires immediately if the new time zone is already past quiet hours).
 */
class BootReceiver(
    private val logRefusal: (String, Throwable) -> Unit = { message, e -> Log.w("BootReceiver", message, e) },
    private val onRestore: (Context, String) -> Unit = { ctx, action ->
        ConversationNotifier(ctx).ensureChannels()
        if (action == Intent.ACTION_MY_PACKAGE_REPLACED) {
            AppPrefs(ctx).needsUnreadReplay = true
        }
        AlertRuntime.coordinator(ctx).onBootOrAppUpdate()
    },
    private val onTimezoneChange: (Context) -> Unit = { ctx ->
        AlertRuntime.coordinator(ctx).onTimezoneOrSettingsChanged()
    },
) : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        val action = intent.action ?: return
        when (action) {
            Intent.ACTION_TIMEZONE_CHANGED, Intent.ACTION_TIME_CHANGED -> {
                onTimezoneChange(context)
                return
            }
            Intent.ACTION_BOOT_COMPLETED, Intent.ACTION_MY_PACKAGE_REPLACED -> {
                try {
                    onRestore(context, action)
                } catch (e: RuntimeException) {
                    logRefusal("Unable to restore notifications after $action", e)
                }
                try {
                    NotificationStreamService.start(context)
                } catch (e: SecurityException) {
                    logRefusal("Unable to start notification service after $action", e)
                } catch (e: IllegalStateException) {
                    // Includes ForegroundServiceStartNotAllowedException (Android 12+).
                    logRefusal("Unable to start notification service after $action", e)
                }
            }
        }
    }
}
