#!/usr/bin/env python3
"""同步上游 Xanerix/guoapp，验证通过后重编并发布新版本。

任一环节不满足条件即停止且不推送：上游合并冲突时不合并只报告，
静态分析或测试失败时回滚合并，签名指纹变化时拒绝发布。
"""

import argparse
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
from datetime import date
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
UPSTREAM_REMOTE = 'upstream'
UPSTREAM_URL = 'https://github.com/Xanerix/guoapp.git'
FORK_REMOTE = 'origin'
MODULE_DIRECTORY = ROOT / 'bundled-modules' / 'hongguo'
BUNDLED_TARGET = ROOT / 'native' / 'core' / 'bundled' / 'hongguo'
OUTPUT_DIRECTORY = ROOT / 'dist' / 'sync'
ABIS = ('arm64-v8a', 'armeabi-v7a', 'x86_64')
RELEASE_ASSET = 'guoapp-update.json'
NDK_FALLBACK = '27.1.12297006'
GO_TOOLCHAIN = 'go1.26.10'
STORE_REPO = Path(os.environ.get('OPENBOX_REPO', str(Path.home() / 'git' / 'openbox')))


class Stop(Exception):
    pass


def report(code, message):
    print(f'[{code}] {message}', flush=True)
    raise Stop(message)


def run(args, *, cwd=ROOT, env=None, check=True, tail=12):
    merged = {**os.environ, **(env or {})}
    try:
        result = subprocess.run(args, cwd=cwd, env=merged, text=True,
                                stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    except FileNotFoundError:
        report('TOOL', f'缺少可执行命令：{args[0]}')
        raise
    lines = (result.stdout or '').splitlines()
    if result.returncode != 0 and check:
        print('\n'.join(lines[-tail:]), flush=True)
    return result.returncode, result.stdout or ''


def require(condition, code, message):
    if not condition:
        report(code, message)


def slug(version):
    return 'app-v' + version.replace('+', '-')


def current_version():
    text = (ROOT / 'pubspec.yaml').read_text(encoding='utf-8')
    match = re.search(r'^version:\s*(\d+\.\d+\.\d+)\+(\d+)\s*$', text, re.MULTILINE)
    require(match is not None, 'PUBSPEC', '无法解析 pubspec.yaml 的 version')
    return match.group(1), int(match.group(2))


def bump_patch(base):
    major, minor, patch = base.split('.')
    return f'{major}.{minor}.{int(patch) + 1}'


def set_version(base, build):
    path = ROOT / 'pubspec.yaml'
    text = path.read_text(encoding='utf-8')
    path.write_text(re.sub(r'^version:.*$', f'version: {base}+{build}', text, count=1, flags=re.MULTILINE),
                    encoding='utf-8')


def release_exists(tag):
    code, _ = run(['gh', 'release', 'view', tag, '--repo', repo_slug()], check=False)
    return code == 0


def repo_slug():
    _, url = run(['git', 'remote', 'get-url', FORK_REMOTE])
    match = re.search(r'github\.com[:/]([^/]+)/([^/.]+)', url.strip())
    require(match is not None, 'REMOTE', '无法从 origin 解析 GitHub 仓库')
    return f'{match.group(1)}/{match.group(2)}'


def release_certificate(tag):
    code, text = run(['gh', 'release', 'view', tag, '--repo', repo_slug(), '--json', 'assets',
                      '--jq', '.assets[] | select(.name | endswith(".apk"))'
                                ' | .name + "\\t" + .url'], check=False)
    if code != 0 or not text.strip():
        return ''
    name, url = text.strip().splitlines()[0].split('\t')
    download = ROOT / 'dist' / 'sync-probe' / name
    download.parent.mkdir(parents=True, exist_ok=True)
    with open(download, 'wb') as handle:
        result = subprocess.run(['gh', 'api', url, '-H', 'Accept: application/octet-stream'],
                                cwd=ROOT, stdout=handle, stderr=subprocess.DEVNULL)
    if result.returncode != 0:
        return ''
    try:
        return certificate_of(download)
    finally:
        download.unlink(missing_ok=True)


def certificate_of(apk):
    if not apk.is_file():
        return ''
    signers = sorted((Path.home() / 'Android' / 'Sdk' / 'build-tools').glob('*/apksigner'))
    if not signers:
        return ''
    code, text = run([str(signers[-1]), 'verify', '--print-certs', str(apk)], check=False)
    if code != 0:
        return ''
    match = re.search(r'certificate SHA-256 digest:\s*([0-9a-f]+)', text)
    return match.group(1) if match else ''


def changelog_section(base, build):
    heading = f'## {base}+{build}'
    lines = (ROOT / 'CHANGELOG.md').read_text(encoding='utf-8').splitlines()
    body = []
    inside = False
    for line in lines:
        if line.strip() == heading:
            inside = True
            continue
        if inside:
            if line.startswith('## '):
                break
            if line.strip():
                body.append(line.strip())
    return body


def upstream_titles(revision):
    _, text = run(['git', 'log', '--no-merges', '--format=%s', revision])
    titles = []
    for line in text.splitlines():
        raw = line.strip()
        if not raw or raw.startswith(('docs:', 'chore(', 'build(')):
            continue
        title = re.sub(r'^[a-z]+(\([^)]*\))?!?:\s*', '', raw)
        if title and title not in titles:
            titles.append(title)
    return titles


def published_changelog_titles():
    """已写进更新日志的条目，用于去重（上游会往自己的节里持续追加）。"""
    titles = set()
    text = (ROOT / 'CHANGELOG.md').read_text(encoding='utf-8')
    for block in re.findall(r'^## [0-9].*?(?=^## |\Z)', text, re.S | re.M):
        for line in block.splitlines():
            raw = line.strip()
            if raw.startswith('- '):
                titles.add(raw[2:50])
    return titles


def resolve_changelog_conflict():
    """两侧各自在顶部追加新节造成的冲突：保留本侧历史，收集上游条目供新版本节使用。"""
    path = ROOT / 'CHANGELOG.md'
    lines = path.read_text(encoding='utf-8').split('\n')
    kept, theirs, i = [], [], 0
    while i < len(lines):
        if lines[i].startswith('<<<<<<<'):
            middle = lines.index('=======', i)
            end = next(n for n in range(middle, len(lines)) if lines[n].startswith('>>>>>>>'))
            kept.extend(lines[i + 1:middle])
            theirs.extend(line.strip() for line in lines[middle + 1:end]
                          if line.strip().startswith('- '))
            i = end + 1
            continue
        kept.append(lines[i])
        i += 1
    path.write_text('\n'.join(kept), encoding='utf-8')
    seen, fresh = published_changelog_titles(), []
    for line in theirs:
        if line[2:50] in seen:
            continue
        seen.add(line[2:50])
        fresh.append(line[2:])
    return fresh


def setup_environment():
    """把 Flutter、Go 工具链与 Android SDK 写进进程环境，后续所有命令继承。"""
    flutter_bin = Path.home() / 'flutter' / 'bin'
    if (flutter_bin / 'flutter').is_file():
        os.environ['PATH'] = f'{flutter_bin}:{os.environ.get("PATH", "")}'
    os.environ.setdefault('ANDROID_HOME', str(Path.home() / 'Android' / 'Sdk'))
    os.environ['ANDROID_SDK_ROOT'] = os.environ['ANDROID_HOME']
    ndk_root = Path.home() / 'Android' / 'Sdk' / 'ndk'
    versions = sorted(p.name for p in ndk_root.iterdir() if p.is_dir()) if ndk_root.is_dir() else []
    wanted = '28.2.13676358'
    os.environ['ANDROID_NDK_HOME'] = str(ndk_root / (wanted if wanted in versions else
                                                     (versions[-1] if versions else NDK_FALLBACK)))
    modcache = run(['go', 'env', 'GOMODCACHE'])[1].strip()
    toolchain = Path(modcache) / 'golang.org' / f'toolchain@v0.0.1-{GO_TOOLCHAIN}.linux-amd64' / 'bin'
    if toolchain.is_dir():
        os.environ['PATH'] = f'{toolchain}:{os.environ["PATH"]}'
        os.environ['GOTOOLCHAIN'] = 'local'
        os.environ['GOPROXY'] = 'https://goproxy.cn,direct'
        os.environ['GOSUMDB'] = 'off'
        os.environ['GOFLAGS'] = '-mod=mod'
    os.environ['BUNDLED_MODULES'] = str(MODULE_DIRECTORY.relative_to(ROOT))


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--dry-run', action='store_true', help='只检查与合并验证，不构建不发布')
    options = parser.parse_args()

    require(shutil.which('gh'), 'TOOL', '缺少 gh 命令')
    require(shutil.which('flutter') or (Path.home() / 'flutter' / 'bin' / 'flutter').is_file(),
            'TOOL', '缺少 flutter 命令')
    code, _ = run(['gh', 'auth', 'status'], check=False)
    require(code == 0, 'AUTH', 'gh 未登录，无法发布')

    setup_environment()
    os.environ['PROJECT_URL'] = 'https://github.com/' + repo_slug()

    _, status = run(['git', 'status', '--porcelain', '--untracked-files=no'])
    require(not status.strip(), 'DIRTY', '工作区有未提交改动，先处理再同步')

    code, _ = run(['git', 'remote', 'get-url', UPSTREAM_REMOTE], check=False)
    if code != 0:
        run(['git', 'remote', 'add', UPSTREAM_REMOTE, UPSTREAM_URL])

    code, _ = run(['git', 'fetch', '--no-tags', UPSTREAM_REMOTE])
    require(code == 0, 'FETCH', '拉取上游失败')
    run(['git', 'fetch', FORK_REMOTE], check=False)

    revision = f'HEAD..{UPSTREAM_REMOTE}/main'
    _, ahead = run(['git', 'rev-list', '--count', revision])
    incoming = int(ahead.strip() or 0)

    _, local_ahead = run(['git', 'rev-list', '--count', f'{FORK_REMOTE}/main..HEAD'])
    unpublished_commits = int(local_ahead.strip() or 0)

    base, build = current_version()
    tag = slug(f'{base}+{build}')
    already_published = release_exists(tag)

    if incoming == 0 and unpublished_commits == 0 and already_published:
        print(f'[OK] 上游无新提交，{base}+{build} 已发布，无需动作', flush=True)
        return 0

    print(f'[INFO] 上游新提交 {incoming} 个，本地未推送提交 {unpublished_commits} 个，'
          f'当前版本 {base}+{build} 发布状态 {already_published}', flush=True)

    notes_titles = []
    notes_entries = []
    if incoming:
        code, text = run(['git', 'merge-tree', '--write-tree', '--name-only',
                          'HEAD', f'{UPSTREAM_REMOTE}/main'], check=False)
        if code != 0:
            lines = text.splitlines()
            conflicts = []
            for line in lines[1:]:
                if not line.strip():
                    break
                conflicts.append(line.strip())
            if set(conflicts) != {'CHANGELOG.md'}:
                print('[CONFLICT] 上游合并存在冲突，按约定不合并、不发布，等待人工处理：', flush=True)
                for line in conflicts[:30]:
                    print('  - ' + line, flush=True)
                return 2
            print('[INFO] 冲突仅在 CHANGELOG.md，是两侧各自追加新节的必然冲突，'
                  '自动保留本侧历史并把上游条目并入新版本节', flush=True)

        before = run(['git', 'rev-parse', 'HEAD'])[1].strip()
        merge_message = f'Merge {UPSTREAM_REMOTE}/main: 同步上游改动'
        code, _ = run(['git', '-c', 'user.name=' + author()[0], '-c', 'user.email=' + author()[1],
                       'merge', '--no-ff', '--no-commit', '-m', merge_message,
                       f'{UPSTREAM_REMOTE}/main'], check=False)
        if code != 0:
            _, conflicted = run(['git', 'diff', '--name-only', '--diff-filter=U'], check=False)
            if set(conflicted.split()) - {'CHANGELOG.md'}:
                run(['git', 'merge', '--abort'], check=False)
                report('MERGE', '实际合并出现 CHANGELOG 之外的冲突，已回滚，等待人工处理')
            notes_entries = resolve_changelog_conflict()
            run(['git', 'add', 'CHANGELOG.md'], check=False)
        code, _ = run(['git', '-c', 'user.name=' + author()[0], '-c', 'user.email=' + author()[1],
                       'commit', '-q', '-m', merge_message], check=False)
        if code != 0:
            run(['git', 'merge', '--abort'], check=False)
            run(['git', 'reset', '--hard', before], check=False)
            report('MERGE', '合并提交失败，已回滚，等待人工处理')
        notes_titles = upstream_titles(f'{before}..{UPSTREAM_REMOTE}/main')
        print(f'[INFO] 已合并上游 {incoming} 个提交', flush=True)
    else:
        before = run(['git', 'rev-parse', 'HEAD'])[1].strip()

    def rollback():
        run(['git', 'reset', '--hard', before], check=False)

    for label, args in (
        ('dart analyze', ['dart', 'analyze', 'lib', 'test']),
        ('flutter test', ['flutter', 'test']),
    ):
        code, _ = run(args, check=False)
        if code != 0:
            rollback()
            report('TEST', f'{label} 失败，已回滚合并，不发布')

    native = ROOT / 'native'
    code, _ = run(['go', 'vet', './core/'], cwd=native, check=False)
    if code != 0:
        rollback()
        report('TEST', 'go vet 失败，已回滚合并，不发布')
    code, _ = run(['go', 'test', './core/'], cwd=native, check=False)
    if code != 0:
        rollback()
        report('TEST', 'go test 失败，已回滚合并，不发布')

    require((MODULE_DIRECTORY / 'manifest.json').is_file() and (MODULE_DIRECTORY / 'main.js').is_file(),
            'MODULE', f'缺少内置站源模块 {MODULE_DIRECTORY}，官方包必须内置红果，停止发布')

    if options.dry_run:
        rollback()
        if already_published:
            next_base = bump_patch(base) if incoming else base
            next_version = f'{next_base}+{build + 1}'
            action = f'发布新版本 {next_version}（tag {slug(next_version)}）'
        else:
            next_version = f'{base}+{build}'
            action = f'沿用 {next_version} 覆盖重发（tag {slug(next_version)}）'
        print(f'[DRY-RUN] 合并与全部验证通过；正式发布时{action}；本次已回滚，未改动仓库', flush=True)
        return 0

    if already_published:
        titles = (notes_entries or notes_titles) if incoming else changelog_section(base, build)
        if incoming:
            base = bump_patch(base)
        build += 1
        require(build < 1000, 'VERSION',
                f'构建号将到 {build}，超出 Android versionCode 的 1000 上限，需人工处理')
        set_version(base, build)
        section = '\n'.join(f'- {t}' for t in titles) or '- 同步上游改动。'
        text = (ROOT / 'CHANGELOG.md').read_text(encoding='utf-8')
        text = text.replace('\n## ', f'\n## {base}+{build}\n\n{section}\n\n## ', 1)
        (ROOT / 'CHANGELOG.md').write_text(text, encoding='utf-8')
        run(['git', 'add', 'pubspec.yaml', 'CHANGELOG.md'])
        run(['git', '-c', 'user.name=' + author()[0], '-c', 'user.email=' + author()[1],
             'commit', '-q', '-m', f'chore(release): {base}+{build}'])
        print(f'[INFO] 版本递增到 {base}+{build}', flush=True)
    else:
        print(f'[INFO] 当前版本 {base}+{build} 尚未发布，沿用并覆盖重发', flush=True)

    new_tag = slug(f'{base}+{build}')

    code, _ = run(['python3', 'scripts/build_native.py', '--platform', 'android'], check=False)
    require(code == 0, 'NATIVE', 'Go 核心编译失败，未发布')
    require((BUNDLED_TARGET / 'main.js').is_file(), 'NATIVE', '核心编译后未内置红果模块，未发布')

    intermediates = ROOT / 'build' / 'app' / 'intermediates'
    for name in ('merged_jni_libs', 'merged_native_libs', 'stripped_native_libs'):
        shutil.rmtree(intermediates / name, ignore_errors=True)
    shutil.rmtree(ROOT / 'build' / 'app' / 'outputs' / 'flutter-apk', ignore_errors=True)

    code, _ = run(['flutter', 'build', 'apk', '--release', '--split-per-abi',
                   '--dart-define=PROJECT_URL=' + os.environ['PROJECT_URL']], check=False)
    require(code == 0, 'BUILD', 'APK 构建失败，未发布')

    if OUTPUT_DIRECTORY.is_dir():
        shutil.rmtree(OUTPUT_DIRECTORY)
    OUTPUT_DIRECTORY.mkdir(parents=True, exist_ok=True)
    built = ROOT / 'build' / 'app' / 'outputs' / 'flutter-apk'
    renamed = []
    for abi in ABIS:
        source = built / f'app-{abi}-release.apk'
        require(source.is_file(), 'BUILD', f'缺少 {abi} 构建产物')
        target = OUTPUT_DIRECTORY / f'guoapp-{base}+{build}-{abi}.apk'
        shutil.copy2(source, target)
        renamed.append(target)
    require(len(renamed) == len(ABIS), 'BUILD', '产物数量不符')

    (OUTPUT_DIRECTORY / 'notes.md').write_text(
        '\n'.join(changelog_section(base, build)) + '\n', encoding='utf-8')
    code, _ = run(['python3', 'scripts/release_manifest.py', '--directory', str(OUTPUT_DIRECTORY),
                   '--version', f'{base}+{build}',
                   '--output', str(OUTPUT_DIRECTORY / RELEASE_ASSET),
                   '--notes-file', str(OUTPUT_DIRECTORY / 'notes.md')], check=False)
    require(code == 0, 'MANIFEST', '更新清单生成失败，未发布')

    manifest = json.loads((OUTPUT_DIRECTORY / RELEASE_ASSET).read_text(encoding='utf-8'))
    for abi in ABIS:
        entry = manifest['assets'].get('android-' + abi)
        require(entry is not None, 'MANIFEST', f'清单缺少通道 android-{abi}')
        digest = hashlib.md5((OUTPUT_DIRECTORY / entry['file']).read_bytes()).hexdigest()
        require(digest == entry['md5'], 'MANIFEST', f'{abi} 清单校验值与产物不符')

    certificate = certificate_of(OUTPUT_DIRECTORY / f'guoapp-{base}+{build}-arm64-v8a.apk')
    require(certificate, 'SIGN', '无法读取新包签名指纹，未发布')
    previous = ''
    _, tags = run(['gh', 'release', 'list', '--repo', repo_slug(), '--limit', '5',
                   '--json', 'tagName', '--jq', '.[].tagName'], check=False)
    for candidate in tags.split():
        if candidate != new_tag:
            previous = release_certificate(candidate)
            if previous:
                break
    if previous:
        require(previous == certificate, 'SIGN',
                f'签名指纹与已发布版本不一致（{previous[:12]}… != {certificate[:12]}…），'
                '覆盖安装会失败，已停止发布')
    print(f'[INFO] 签名指纹 {certificate[:12]}… 校验通过', flush=True)

    notes = (OUTPUT_DIRECTORY / 'notes.md').read_text(encoding='utf-8').strip()
    notes = f'{notes}\n\n同步上游 Xanerix/guoapp 改动，内置红果站源。' if notes \
        else '同步上游 Xanerix/guoapp 改动，内置红果站源。'
    files = [str(p) for p in renamed] + [str(OUTPUT_DIRECTORY / RELEASE_ASSET)]

    # GitHub 要求 Release 的目标提交已经推送，先推 main 再发布。
    code, _ = run(['git', 'push', FORK_REMOTE, 'HEAD:main'], check=False)
    require(code == 0, 'PUSH', '推送 main 失败，Release 需要已推送的提交作为目标，未发布')
    head_sha = run(['git', 'rev-parse', 'HEAD'])[1].strip()

    if release_exists(new_tag):
        code, text = run(['gh', 'release', 'upload', new_tag, *files,
                          '--repo', repo_slug(), '--clobber'], check=False)
        if code != 0:
            print(text.strip()[-400:], flush=True)
        require(code == 0, 'RELEASE',
                f'Release {new_tag} 已存在但更新资产失败，代码已推送，需手工补传产物')
    else:
        code, text = run(['gh', 'release', 'create', new_tag, *files, '--repo', repo_slug(),
                          '--target', head_sha,
                          '--title', f'小果影视 {base}+{build}', '--notes', notes], check=False)
        if code != 0:
            print(text.strip()[-400:], flush=True)
        require(code == 0, 'RELEASE',
                f'Release {new_tag} 创建失败，代码已推送，需手工发布 {base}+{build}')

    # gh 创建 Release 时已在远端建 tag，只有本地存在同名 tag 时才需要补推。
    if run(['git', 'rev-parse', '-q', '--verify', f'refs/tags/{new_tag}'], check=False)[0] == 0:
        run(['git', 'push', FORK_REMOTE, f'tags/{new_tag}'], check=False)

    sync_openbox_store(base, build)
    print(f'[OK] 已发布 {base}+{build}（tag {new_tag}），合并上游 {incoming} 个提交', flush=True)
    return 0


def sync_openbox_store(base, build):
    """发布后把新版本同步到开源聚宝盆商店：上传 APK、更新索引并推送。"""
    if not (STORE_REPO / '.git').exists():
        print(f'[WARN] 未找到开源聚宝盆仓库 {STORE_REPO}，商店未更新', flush=True)
        return
    _, status = run(['git', '-C', str(STORE_REPO), 'status', '--porcelain', '--untracked-files=no'],
                    check=False)
    if status.strip():
        print('[WARN] 开源聚宝盆工作区不干净，商店未更新', flush=True)
        return
    code, _ = run(['git', '-C', str(STORE_REPO), 'fetch', 'origin', 'main'], check=False)
    if code != 0:
        print('[WARN] 拉取开源聚宝盆失败，商店未更新', flush=True)
        return
    code, _ = run(['git', '-C', str(STORE_REPO), 'merge', '--ff-only', 'origin/main'], check=False)
    if code != 0:
        print('[WARN] 开源聚宝盆无法快进到 origin/main，商店未更新', flush=True)
        return
    _, remote = run(['git', '-C', str(STORE_REPO), 'config', '--get', 'remote.origin.url'],
                    check=False)
    match = re.search(r'github\.com[:/]([^/]+)/([^/.]+)', remote.strip())
    if match is None:
        print('[WARN] 无法解析开源聚宝盆仓库地址，商店未更新', flush=True)
        return
    store_slug = f'{match.group(1)}/{match.group(2)}'
    source = OUTPUT_DIRECTORY / f'guoapp-{base}+{build}-arm64-v8a.apk'
    if not source.is_file():
        print(f'[WARN] 缺少 {source}，商店未更新', flush=True)
        return
    asset = f'guoapp-{base}+{build}.apk'
    with tempfile.TemporaryDirectory(prefix='store-') as staging:
        hosted = Path(staging) / asset
        shutil.copy2(source, hosted)
        code, _ = run(['gh', 'release', 'upload', 'apks', str(hosted), '--clobber',
                       '-R', store_slug], check=False)
    if code != 0:
        print('[WARN] 上传 APK 到开源聚宝盆失败，商店未更新', flush=True)
        return
    md5 = hashlib.md5(source.read_bytes()).hexdigest()
    size = source.stat().st_size
    for rel in ('store/store.json', 'app/src/main/assets/store_seed.json'):
        path = STORE_REPO / rel
        data = json.loads(path.read_text(encoding='utf-8'))
        entry = next((item for item in data.get('apps', []) if item.get('id') == 'guoapp'), None)
        if entry is None:
            print(f'[WARN] {rel} 缺少 guoapp 条目，商店未更新', flush=True)
            return
        entry['versionName'] = f'{base}+{build}'
        entry['apk'] = f'https://github.com/{store_slug}/releases/download/apks/{asset}'
        entry['md5'] = md5
        entry['size'] = size
        data['updatedAt'] = date.today().isoformat()
        path.write_text(json.dumps(data, ensure_ascii=False, indent=2) + '\n', encoding='utf-8')
    run(['git', '-C', str(STORE_REPO), 'add', 'store/store.json',
         'app/src/main/assets/store_seed.json'])
    _, changed = run(['git', '-C', str(STORE_REPO), 'status', '--porcelain',
                      '--untracked-files=no'], check=False)
    if not changed.strip():
        print(f'[STORE] 开源聚宝盆商店已是 {base}+{build}', flush=True)
        return
    code, _ = run(['git', '-C', str(STORE_REPO), '-c', 'user.name=' + author()[0],
                   '-c', 'user.email=' + author()[1], 'commit', '-q', '-m',
                   f'store: 更新 小果影视 到 {base}+{build}'], check=False)
    if code != 0:
        print('[WARN] 提交开源聚宝盆改动失败，商店未更新', flush=True)
        return
    code, _ = run(['git', '-C', str(STORE_REPO), 'push', 'origin', 'main'], check=False)
    if code != 0:
        print('[WARN] 推送开源聚宝盆失败，商店未更新', flush=True)
        return
    print(f'[STORE] 已同步开源聚宝盆商店 {base}+{build}', flush=True)


def author():
    name = run(['git', 'log', '-1', '--format=%an'])[1].strip() or 'guoapp-sync'
    email = run(['git', 'log', '-1', '--format=%ae'])[1].strip() or 'guoapp-sync@localhost'
    return name, email


if __name__ == '__main__':
    try:
        sys.exit(main())
    except Stop as stop:
        print(f'[STOP] {stop}', flush=True)
        sys.exit(1)
