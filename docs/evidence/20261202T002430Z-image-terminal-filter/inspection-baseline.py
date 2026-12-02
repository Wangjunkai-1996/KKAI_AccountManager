import datetime
import hashlib
import json
import sqlite3
from pathlib import Path
rid = '20261202T002430Z-image-terminal-filter'
release = Path('/opt/openai-login/releases') / rid
paths = [Path('/var/lib/openai-login/backups') / ('accounts-before-' + rid + '.db'), Path('/var/lib/openai-login/data/accounts.db')]
sets = []
for path in paths:
    with sqlite3.connect(path.as_uri() + '?mode=ro', uri=True, timeout=4) as db:
        data = db.execute('SELECT last_complete_error_ids FROM sub2_inspection_inventory').fetchall()
        values = sorted({item for row in data for item in json.loads(row[0] or '[]')})
        sets.append(values)
report = {'release_id': rid, 'checked_at': datetime.datetime.now(datetime.timezone.utc).isoformat(),
          'before_error_count': len(sets[0]), 'after_error_count': len(sets[1]), 'same_error_ids': sets[0] == sets[1],
          'error_ids_sha256': hashlib.sha256(json.dumps(sets[1], separators=(',', ':')).encode()).hexdigest()}
(release / 'INSPECTION_BASELINE.json').write_text(json.dumps(report, indent=2) + '\n')
print(json.dumps(report))
