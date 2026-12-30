import 'dart:async';

import 'package:flutter/material.dart';

import '../app_language.dart';
import '../app_update.dart';
import '../core_bridge.dart';
import '../local_store.dart';
import '../update_launcher.dart';
import 'app_scope.dart';
import 'modules/module_update_prompt.dart';
import 'widgets/focus_ring.dart';

var _backgroundStarted = false;
var _checked = false;
const _manualCooldown = Duration(seconds: 30);
DateTime? _lastManualCheck;
AppUpdate? _lastManualUpdate;

enum _UpdateChoice { mute, skip, dismiss, update }

void startBackgroundStartupTasks(BuildContext context, LocalStore store) {
  final repository = AppScope.of(context).repository;
  repository.bundledUpdates.start();
  if (_backgroundStarted) return;
  _backgroundStarted = true;
  if (store.shareUsage) {
    unawaited(
      currentAppVersion()
          .then((current) => repository.reportUsage(current))
          .catchError((_) {}),
    );
  }
}

Future<void> runStartupChecks(
  BuildContext context,
  LocalStore store, {
  bool checkModules = true,
}) async {
  startBackgroundStartupTasks(context, store);
  await _checkAppUpdateAtStartup(context, store);
  if (checkModules && context.mounted) {
    await checkModuleUpdatesAtStartup(context, store);
  }
}

Future<void> _checkAppUpdateAtStartup(
  BuildContext context,
  LocalStore store,
) async {
  if (_checked) return;
  _checked = true;
  final repository = AppScope.of(context).repository;
  final String current;
  final AppUpdate update;
  try {
    current = await currentAppVersion();
    if (!store.checkUpdates) return;
    final latest = await repository.checkUpdate(current);
    if (latest == null) return;
    update = latest;
  } catch (_) {
    return;
  }
  if (update.version == store.ignoredUpdate || !context.mounted) return;
  final choice = await _askUpdate(context, current, update, manual: false);
  switch (choice) {
    case _UpdateChoice.mute:
      await store.setCheckUpdates(false);
    case _UpdateChoice.skip:
      await store.setIgnoredUpdate(update.version);
    case _UpdateChoice.update:
      if (context.mounted) await _openStore(context);
    case _UpdateChoice.dismiss || null:
      return;
  }
}

Future<void> checkUpdateManually(BuildContext context) async {
  final repository = AppScope.of(context).repository;
  final messenger = ScaffoldMessenger.of(context);
  final String current;
  final AppUpdate? update;
  try {
    current = await currentAppVersion();
    final last = _lastManualCheck;
    if (last != null && DateTime.now().difference(last) < _manualCooldown) {
      update = _lastManualUpdate;
    } else {
      update = await repository.checkUpdate(current);
      _lastManualCheck = DateTime.now();
      _lastManualUpdate = update;
    }
  } catch (failure) {
    messenger.showSnackBar(
      SnackBar(
        content: Text(switch (failure) {
          AppFailure() when failure.rawMessage.startsWith('检查更新失败：') =>
            failure.message,
          AppFailure() => tr('检查更新失败：{0}', [failure]),
          _ => tr('检查更新失败，请稍后再试'),
        }),
      ),
    );
    return;
  }
  if (update == null) {
    messenger.showSnackBar(SnackBar(content: Text(tr('已是最新版本'))));
    return;
  }
  if (!context.mounted) return;
  final choice = await _askUpdate(context, current, update, manual: true);
  if (!context.mounted) return;
  if (choice == _UpdateChoice.update) await _openStore(context);
}

Future<_UpdateChoice?> _askUpdate(
  BuildContext context,
  String current,
  AppUpdate update, {
  required bool manual,
}) {
  return showDialog<_UpdateChoice>(
    context: context,
    builder: (dialogContext) => AlertDialog(
      title: Text(tr('发现新版本 {0}', [update.version])),
      content: SingleChildScrollView(
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Text(
              manual
                  ? tr('当前版本 {0}。', [current])
                  : tr('当前版本 {0}。选「不再提醒」后可在设置 › 关于中重新打开检查更新。', [current]),
            ),
            if (update.notes.isNotEmpty) ...[
              const SizedBox(height: 12),
              Text(update.notes),
            ],
          ],
        ),
      ),
      actions: [
        for (final (choice, label) in [
          if (!manual) (_UpdateChoice.mute, tr('不再提醒')),
          if (!manual) (_UpdateChoice.skip, tr('忽略此版本')),
          (_UpdateChoice.dismiss, tr('忽略')),
        ])
          FocusRing(
            child: TextButton(
              onPressed: () => Navigator.pop(dialogContext, choice),
              child: Text(label),
            ),
          ),
        FocusRing(
          child: FilledButton(
            autofocus: true,
            onPressed: () => Navigator.pop(dialogContext, _UpdateChoice.update),
            child: Text(tr('更新')),
          ),
        ),
      ],
    ),
  );
}

Future<void> _openStore(BuildContext context) async {
  final opened = await UpdateLauncher.openStore();
  if (opened) return;
  if (!context.mounted) return;
  await showDialog<void>(
    context: context,
    builder: (dialogContext) => AlertDialog(
      content: Text(tr('无法正常升级，请先下载安装开源聚宝盆')),
      actions: [
        FilledButton(
          autofocus: true,
          onPressed: () => Navigator.pop(dialogContext),
          child: Text(tr('确定')),
        ),
      ],
    ),
  );
}
