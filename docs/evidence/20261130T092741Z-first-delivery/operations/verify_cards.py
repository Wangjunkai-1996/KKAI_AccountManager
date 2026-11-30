"""Check the deployed account counters and sort API using read-only requests."""
import hashlib
import json
from auth_ops import open_local


def verify(port, release, phase):
    def read(path):
        with open_local('http://127.0.0.1:' + str(port) + path, timeout=15) as response:
            assert response.status == 200
            return response.read()

    meta = json.loads((release / 'SOURCE.json').read_text())
    for route, digest in meta['assets'].items():
        assert hashlib.sha256(read(route)).hexdigest() == digest, route
    html = read('/').decode()
    assert 'imageSupplyGeneratedSort' in html and 'qs-generated-mobile' in html
    assert '具体阶段和原因未记录' in read('/api/image-supply-quota.js').decode()
    samples = []
    for sort in ('generated_desc', 'generated_asc', 'last_used_desc'):
        path = '/api/image-supply/accounts?view=bindings&page_size=100&sort=' + sort
        result = json.loads(read(path))
        rows = result['rows']
        assert rows and len(rows) == min(result['total'], 100)
        assert len({row['account_id'] for row in rows}) == len(rows)
        values = [row['image_supply']['successful_images_total'] for row in rows]
        assert all(type(value) is int and value >= 0 for value in values)
        if sort.startswith('generated_'):
            assert values == sorted(values, reverse=sort == 'generated_desc')
        samples.append({'sort': sort, 'rows': len(rows), 'total': result['total']})
    evidence = {'phase': phase, 'assets_match': True, 'counter_column_present': True,
                'diagnostics_preserved': True, 'sort_requests': samples}
    (release / (phase.upper() + '_CARDS_ACCEPTANCE.json')).write_text(json.dumps(evidence, indent=2) + '\n')
    print(json.dumps(evidence), flush=True)
