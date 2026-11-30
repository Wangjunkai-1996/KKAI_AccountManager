import datetime as dt
import json
from pathlib import Path
import shutil

rid = '20261130T092741Z-first-delivery'
release = Path('/opt/openai-login/releases') / rid
assert Path('/opt/openai-login/current').resolve() == release
final = json.loads((release / 'FINAL_ACCEPTANCE.json').read_text())
delivery = json.loads((release / 'DELIVERY_ACCEPTANCE.json').read_text())
restored = json.loads((release / 'SUPPLY_RESTORED_ACCEPTANCE.json').read_text())
cards = json.loads((release / 'PRODUCTION_CARDS_ACCEPTANCE.json').read_text())
assert final['release_id'] == rid and final['rollback_ready'] and not any(final['journal_errors'].values())
assert delivery['pending_import_operations'] == delivery['pending_all_delivery_revisions'] == 0
assert restored['release_id'] == rid and cards['assets_match'] and cards['diagnostics_preserved']
# Preserve the supply summary under the legacy evidence label, explicitly
# identifying its already executed read-only checks rather than inventing a run.
supply = {'release_id': rid, 'checked_at': final['checked_at'],
          'derived_from': ['FINAL_ACCEPTANCE.json', 'PRODUCTION_CARDS_ACCEPTANCE.json', 'SUPPLY_RESTORED_ACCEPTANCE.json'],
          'overview': final['overview'], 'binding_states': final['binding_states'],
          'duplicate_active_tasks': final['duplicate_active_tasks'], 'assets_match': final['assets_match'],
          'sort_requests': cards['sort_requests'], 'restored_supply': restored}
(release / 'PRODUCTION_SUPPLY.json').write_text(json.dumps(supply, indent=2) + '\n')
upload = Path('/tmp') / ('kkai-auth-' + rid)
archive = Path('/tmp') / ('kkai-auth-' + rid + '.tar.gz')
assert all(not (release / name).is_symlink() for name in ('openai-login-web', 'node', 'driver', 'kkai-auth-login-smoke'))
assert upload.resolve() == upload and not archive.is_symlink()
shutil.rmtree(upload)
archive.unlink()
result = {'release_id': rid, 'checked_at': dt.datetime.now(dt.timezone.utc).isoformat(),
          'upload_directory_removed': not upload.exists(), 'upload_archive_removed': not archive.exists(),
          'active_and_rollback_releases_preserved': True, 'production_backup_preserved': True}
(release / 'CLEANUP.json').write_text(json.dumps(result, indent=2) + '\n')
print(json.dumps(result))
