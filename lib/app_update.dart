import 'package:package_info_plus/package_info_plus.dart';

const appBuildChannel = String.fromEnvironment('BUILD_CHANNEL');

class AppUpdate {
  const AppUpdate({
    required this.version,
    required this.url,
    this.notes = '',
    this.updatable = false,
    this.downloadUrl = '',
  });
  final String version;
  final String url;
  final String notes;
  final bool updatable;
  final String downloadUrl;
}

int baseBuildNumber(String buildNumber) =>
    (int.tryParse(buildNumber) ?? 0) % 1000;

class UpdateProgress {
  const UpdateProgress({
    this.active = false,
    this.file = '',
    this.path = '',
    this.received = 0,
    this.total = 0,
    this.mirror = '',
    this.error = '',
  });

  factory UpdateProgress.from(Map<Object?, Object?>? data) {
    data ??= const {};
    return UpdateProgress(
      active: data['active'] == true,
      file: data['file'] as String? ?? '',
      path: data['path'] as String? ?? '',
      received: (data['received'] as num?)?.toInt() ?? 0,
      total: (data['total'] as num?)?.toInt() ?? 0,
      mirror: data['mirror'] as String? ?? '',
      error: data['error'] as String? ?? '',
    );
  }

  final bool active;
  final String file;
  final String path;
  final int received;
  final int total;
  final String mirror;
  final String error;

  double get fraction {
    if (total <= 0) return 0;
    final value = received / total;
    return value < 0
        ? 0
        : value > 1
        ? 1
        : value;
  }

  bool get done => !active && error.isEmpty && path.isNotEmpty;
}

String formatDisplayVersion(
  String version, {
  String channel = appBuildChannel,
}) {
  final trimmedVersion = version.trim();
  if (trimmedVersion.isEmpty) return '';
  final trimmedChannel = channel.trim();
  if (trimmedChannel.isEmpty) return trimmedVersion;
  return '$trimmedVersion ($trimmedChannel)';
}

Future<String> currentAppVersion() async {
  final info = await PackageInfo.fromPlatform();
  return '${info.version}+${baseBuildNumber(info.buildNumber)}';
}
