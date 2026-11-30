import 'dart:async';

import 'package:flutter/material.dart';
import 'package:path/path.dart' as path;
import 'package:path_provider/path_provider.dart';

import '../app_language.dart';
import '../app_update.dart';
import '../core_bridge.dart';
import '../update_install.dart';

Future<String> updateStorageDirectory() async {
  final external = await getExternalStorageDirectory();
  if (external == null) throw const UpdateInstallFailure('未能取得应用存储目录');
  return path.join(external.path, 'updates');
}

Future<bool> runInAppUpdate(
  BuildContext context,
  AppRepository repository,
  AppUpdate update,
) async {
  if (!UpdateInstall.supported || !update.updatable) return false;
  final messenger = ScaffoldMessenger.of(context);
  if (!await UpdateInstall.canInstall()) {
    if (!context.mounted) return false;
    final granted = await _askInstallPermission(context);
    if (!granted) return false;
    if (!context.mounted) return false;
    if (!await UpdateInstall.canInstall()) {
      messenger.showSnackBar(
        SnackBar(content: Text(tr('尚未获得安装权限，请在系统设置中允许后重试'))),
      );
      return false;
    }
  }
  final String directory;
  try {
    directory = await updateStorageDirectory();
  } catch (failure) {
    messenger.showSnackBar(
      SnackBar(
        content: Text(
          failure is UpdateInstallFailure ? tr(failure.message) : tr('更新目录不可用'),
        ),
      ),
    );
    return false;
  }
  final current = await currentAppVersion();
  if (!context.mounted) return false;
  try {
    await repository.startUpdateDownload(current, directory);
  } catch (failure) {
    messenger.showSnackBar(
      SnackBar(
        content: Text(
          failure is AppFailure ? tr('下载失败：{0}', [failure]) : tr('下载失败，请稍后再试'),
        ),
      ),
    );
    return false;
  }
  if (!context.mounted) return false;
  final progress = await _showDownloadProgress(context, repository, update);
  if (progress == null) return true;
  if (!progress.done) {
    if (progress.error.isNotEmpty) {
      messenger.showSnackBar(SnackBar(content: Text(progress.error)));
    }
    return false;
  }
  try {
    await UpdateInstall.install(progress.path);
    return true;
  } catch (failure) {
    messenger.showSnackBar(
      SnackBar(
        content: Text(
          failure is UpdateInstallFailure
              ? tr(failure.message)
              : tr('无法打开系统安装器'),
        ),
      ),
    );
    return false;
  }
}

Future<bool> _askInstallPermission(BuildContext context) async {
  final choice = await showDialog<bool>(
    context: context,
    builder: (dialogContext) => AlertDialog(
      title: Text(tr('需要安装权限')),
      content: Text(tr('应用内更新需要允许安装未知应用，是否现在前往系统设置开启？')),
      actions: [
        TextButton(
          onPressed: () => Navigator.pop(dialogContext, false),
          child: Text(tr('取消')),
        ),
        FilledButton(
          autofocus: true,
          onPressed: () => Navigator.pop(dialogContext, true),
          child: Text(tr('去开启')),
        ),
      ],
    ),
  );
  if (choice != true) return false;
  if (!await UpdateInstall.requestInstallPermission()) return false;
  if (!context.mounted) return false;
  final confirmed = await showDialog<bool>(
    context: context,
    builder: (dialogContext) => AlertDialog(
      title: Text(tr('权限开启了吗')),
      content: Text(tr('在系统设置中允许后，点「已开启」继续下载更新。')),
      actions: [
        TextButton(
          onPressed: () => Navigator.pop(dialogContext, false),
          child: Text(tr('还没有')),
        ),
        FilledButton(
          autofocus: true,
          onPressed: () => Navigator.pop(dialogContext, true),
          child: Text(tr('已开启')),
        ),
      ],
    ),
  );
  return confirmed == true && await UpdateInstall.canInstall();
}

Future<UpdateProgress?> _showDownloadProgress(
  BuildContext context,
  AppRepository repository,
  AppUpdate update,
) async {
  var latest = const UpdateProgress();
  final result = await showDialog<UpdateProgress>(
    context: context,
    barrierDismissible: false,
    builder: (dialogContext) => _UpdateProgressDialog(
      repository: repository,
      version: update.version,
      onSettled: (progress) {
        if (!progress.active && Navigator.of(dialogContext).canPop()) {
          Navigator.of(dialogContext).pop(progress);
        }
      },
      onValue: (progress) => latest = progress,
    ),
  );
  if (result == null) {
    unawaited(repository.cancelUpdate().catchError((Object _) {}));
    return latest.active ? null : latest;
  }
  return result;
}

class _UpdateProgressDialog extends StatefulWidget {
  const _UpdateProgressDialog({
    required this.repository,
    required this.version,
    required this.onSettled,
    required this.onValue,
  });

  final AppRepository repository;
  final String version;
  final ValueChanged<UpdateProgress> onSettled;
  final ValueChanged<UpdateProgress> onValue;

  @override
  State<_UpdateProgressDialog> createState() => _UpdateProgressDialogState();
}

class _UpdateProgressDialogState extends State<_UpdateProgressDialog> {
  Timer? _timer;
  UpdateProgress _progress = const UpdateProgress();

  @override
  void initState() {
    super.initState();
    _poll();
    _timer = Timer.periodic(const Duration(milliseconds: 500), (_) => _poll());
  }

  @override
  void dispose() {
    _timer?.cancel();
    super.dispose();
  }

  Future<void> _poll() async {
    try {
      final progress = await widget.repository.updateProgress();
      if (!mounted) return;
      setState(() => _progress = progress);
      widget.onValue(progress);
      if (!progress.active) widget.onSettled(progress);
    } catch (_) {
      if (!mounted) return;
      widget.onSettled(UpdateProgress(error: tr('更新状态读取失败，请稍后再试')));
    }
  }

  @override
  Widget build(BuildContext context) {
    final progress = _progress;
    final percent = progress.total > 0 ? (progress.fraction * 100).round() : 0;
    return AlertDialog(
      title: Text(tr('正在下载 {0}', [widget.version])),
      content: Column(
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          LinearProgressIndicator(
            value: progress.total > 0 ? progress.fraction : null,
            minHeight: 8,
            borderRadius: BorderRadius.circular(4),
          ),
          const SizedBox(height: 12),
          Text(
            progress.total > 0
                ? tr('{0} / {1}（{2}%）', [
                    _size(progress.received),
                    _size(progress.total),
                    percent,
                  ])
                : tr('{0} 已下载', [_size(progress.received)]),
          ),
          if (progress.mirror.isNotEmpty)
            Padding(
              padding: const EdgeInsets.only(top: 4),
              child: Text(
                tr('加速节点：{0}', [progress.mirror]),
                style: Theme.of(context).textTheme.bodySmall,
              ),
            ),
        ],
      ),
      actions: [
        TextButton(
          onPressed: () => Navigator.pop(context),
          child: Text(tr('取消')),
        ),
      ],
    );
  }
}

String _size(int bytes) {
  if (bytes <= 0) return '0 B';
  const units = ['B', 'KB', 'MB', 'GB'];
  var value = bytes.toDouble();
  var index = 0;
  while (value >= 1024 && index < units.length - 1) {
    value /= 1024;
    index += 1;
  }
  return '${value.toStringAsFixed(index == 0 ? 0 : 1)} ${units[index]}';
}
