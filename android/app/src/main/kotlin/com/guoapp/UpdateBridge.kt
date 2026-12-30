package com.guoapp

import android.content.Intent
import android.net.Uri
import android.os.Build
import android.provider.Settings
import androidx.core.content.FileProvider
import io.flutter.plugin.common.MethodChannel
import java.io.File

private const val UPDATE_AUTHORITY_SUFFIX = ".update"
private const val APK_MIME_TYPE = "application/vnd.android.package-archive"
private const val STORE_PACKAGE = "io.github.linwinfan.openboxx"

class UpdateBridge(private val activity: MainActivity) {

    fun onMethodCall(method: String, arguments: Map<String, Any?>, result: MethodChannel.Result) {
        when (method) {
            "canInstall" -> result.success(installPermissionGranted())
            "requestInstallPermission" -> {
                if (installPermissionGranted()) {
                    result.success(true)
                } else if (openInstallPermissionSettings()) {
                    result.success(true)
                } else {
                    result.error("install_permission_unavailable", "系统未提供安装授权页", null)
                }
            }
            "installPackage" -> install(arguments["path"] as? String, result)
            "deletePackage" -> delete(arguments["path"] as? String, result)
            "openStore" -> result.success(openStore())
            else -> result.notImplemented()
        }
    }

    private fun openStore(): Boolean {
        val intent = activity.packageManager.getLaunchIntentForPackage(STORE_PACKAGE)
            ?: return false
        return runCatching { activity.startActivity(intent) }.isSuccess
    }

    private fun install(path: String?, result: MethodChannel.Result) {
        val file = path?.let(::File)
        if (file == null || !file.isFile) {
            result.error("update_package_missing", "更新包不存在，请重新下载", null)
            return
        }
        if (!installPermissionGranted()) {
            result.error("install_permission_missing", "需要先允许安装未知应用", null)
            return
        }
        val uri = runCatching {
            FileProvider.getUriForFile(activity, activity.packageName + UPDATE_AUTHORITY_SUFFIX, file)
        }.getOrNull()
        if (uri == null) {
            result.error("update_package_not_shared", "更新包无法共享给系统安装器", null)
            return
        }
        val launched = runCatching {
            activity.startActivity(
                Intent(Intent.ACTION_VIEW)
                    .setDataAndType(uri, APK_MIME_TYPE)
                    .addFlags(
                        Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_ACTIVITY_NEW_TASK
                    )
            )
        }.isSuccess
        if (launched) {
            result.success(true)
        } else {
            result.error("install_launcher_failed", "系统安装器未能打开", null)
        }
    }

    private fun delete(path: String?, result: MethodChannel.Result) {
        val file = path?.let(::File)
        if (file == null || !file.isFile) {
            result.success(false)
            return
        }
        result.success(runCatching { file.delete() }.getOrDefault(false))
    }

    private fun installPermissionGranted(): Boolean =
        Build.VERSION.SDK_INT < Build.VERSION_CODES.O || activity.packageManager.canRequestPackageInstalls()

    private fun openInstallPermissionSettings(): Boolean {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.O) return false
        return runCatching {
            activity.startActivity(
                Intent(
                    Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
                    Uri.parse("package:" + activity.packageName)
                ).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            )
            true
        }.getOrDefault(false)
    }
}
