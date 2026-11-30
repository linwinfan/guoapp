import 'dart:async';
import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart';

class UpdateInstall {
  static const channel = MethodChannel('duanju/update');

  static bool get supported => !kIsWeb && Platform.isAndroid;

  static Future<bool> canInstall() async {
    if (!supported) return false;
    return await _invoke('canInstall', const {}) == true;
  }

  static Future<bool> requestInstallPermission() async {
    if (!supported) return false;
    return await _invoke('requestInstallPermission', const {}) == true;
  }

  static Future<void> install(String path) =>
      _require('installPackage', {'path': path});

  static Future<void> delete(String path) async {
    if (!supported) return;
    await _invoke('deletePackage', {'path': path});
  }

  static Future<Object?> _invoke(String method, Map<String, Object?> args) async {
    if (!supported) return null;
    try {
      return await channel.invokeMethod<Object?>(method, args);
    } on PlatformException {
      return null;
    } on MissingPluginException {
      return null;
    } on TimeoutException {
      return null;
    }
  }

  static Future<void> _require(String method, Map<String, Object?> args) async {
    if (!supported) throw const UpdateInstallFailure('当前平台不支持应用内更新');
    try {
      await channel.invokeMethod<Object?>(method, args);
    } on PlatformException catch (failure) {
      throw UpdateInstallFailure(
        failure.message == null || failure.message!.isEmpty
            ? '应用更新未能完成'
            : failure.message!,
      );
    } on MissingPluginException {
      throw const UpdateInstallFailure('当前安装包不支持应用内更新');
    }
  }
}

class UpdateInstallFailure implements Exception {
  const UpdateInstallFailure(this.message);
  final String message;

  @override
  String toString() => message;
}
