import 'package:flutter/services.dart';

class UpdateLauncher {
  static const _channel = MethodChannel('duanju/update');

  static Future<bool> openStore() async {
    try {
      return await _channel.invokeMethod<bool>('openStore') == true;
    } on PlatformException {
      return false;
    } on MissingPluginException {
      return false;
    }
  }
}
