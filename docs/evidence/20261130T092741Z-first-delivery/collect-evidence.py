from pathlib import Path
import sys
import tarfile

release = Path('/opt/openai-login/releases/20261130T092741Z-first-delivery')
assert Path('/opt/openai-login/current').resolve() == release
names = [
    'SOURCE.json', 'CANDIDATE_ACCEPTANCE.json', 'CANDIDATE_LOGIN_ACCEPTANCE.json',
    'CANDIDATE_CARDS_ACCEPTANCE.json', 'CANDIDATE_RUNTIME.txt', 'ROLLBACK_RUNTIME.txt',
    'ROLLBACK_PRODUCTION_RUNTIME.txt', 'PRODUCTION_RUNTIME.txt', 'ACCEPTANCE.json',
    'DELAYED_ACCEPTANCE.json', 'PRODUCTION_LOGIN_ACCEPTANCE.json', 'PRODUCTION_CARDS_ACCEPTANCE.json',
    'POST_LOGIN_ACCEPTANCE.json', 'FINAL_ACCEPTANCE.json', 'DELIVERY_ACCEPTANCE.json',
    'DELIVERY_INVENTORY.json', 'SUPPLY_RESTORED_ACCEPTANCE.json', 'operations/image-release-pause.json',
    'PRODUCTION_SUPPLY.json', 'CLEANUP.json',
]
assert all((release / name).is_file() for name in names)
with tarfile.open(fileobj=sys.stdout.buffer, mode='w|gz') as archive:
    for name in names:
        archive.add(release / name, arcname=name)
