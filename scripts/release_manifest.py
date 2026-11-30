import argparse
import hashlib
import json
import re
from pathlib import Path

parser = argparse.ArgumentParser()
parser.add_argument('--directory', default='release')
parser.add_argument('--version', required=True)
parser.add_argument('--output', required=True)
parser.add_argument('--notes-file')
parser.add_argument('--channel', default='stable')
parser.add_argument('--limit', type=int, default=2000)
options = parser.parse_args()

root = Path(__file__).resolve().parents[1]
slug = re.search(r"^\s*slug\s*=\s*'([^']+)'", (root / 'scripts' / 'app_build.py').read_text(encoding='utf-8'), re.MULTILINE)
name = slug.group(1) if slug else 'guoapp'

CHANNELS = {
    f'{name}-{options.version}-arm64-v8a.apk': 'android-arm64-v8a',
    f'{name}-{options.version}-armeabi-v7a.apk': 'android-armeabi-v7a',
    f'{name}-{options.version}-x86_64.apk': 'android-x86_64',
    f'{name}-{options.version}-windows-x64-setup.exe': 'windows-x64-setup',
    f'{name}-{options.version}-windows-x64.zip': 'windows-x64-zip',
    f'{name}-{options.version}-macos-universal.dmg': 'macos-universal-dmg',
    f'{name}-{options.version}-linux-x86_64.AppImage': 'linux-x86_64-appimage',
}

directory = Path(options.directory)
assets = {}
for source in sorted(directory.iterdir()):
    channel = CHANNELS.get(source.name)
    if channel is None or not source.is_file():
        continue
    digest = hashlib.md5()
    with source.open('rb') as handle:
        for block in iter(lambda: handle.read(1 << 20), b''):
            digest.update(block)
    assets[channel] = {'file': source.name, 'md5': digest.hexdigest(), 'size': source.stat().st_size}

notes = ''
if options.notes_file:
    notes = Path(options.notes_file).read_text(encoding='utf-8').strip()
    if len(notes) > options.limit:
        notes = notes[:options.limit].rstrip() + '…'

manifest = {'format': 1, 'version': options.version, 'channel': options.channel, 'assets': assets}
if notes:
    manifest['notes'] = notes

target = Path(options.output)
target.parent.mkdir(parents=True, exist_ok=True)
target.write_text(json.dumps(manifest, ensure_ascii=False, indent=2) + '\n', encoding='utf-8')
print(f'更新清单：{target}（{len(assets)} 个更新包）', flush=True)
