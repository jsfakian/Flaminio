#!/usr/bin/env python3
"""Validate complete measured campaigns; gaps/short runs never become acceptance results."""
import csv
import json
from math import isfinite
from pathlib import Path
import sys


def campaign(path):
    p = Path(path)
    dev, seed, size = (p / 'settings').read_text().split()
    scale = {'K': 1024, 'M': 1024**2, 'G': 1024**3}
    expected = int(size[:-1]) * scale[size[-1]] if size[-1] in scale else int(size)
    elapsed = (int((p / 'end.monotonic').read_text()) - int((p / 'start.monotonic').read_text())) / 1e9
    times, samples, p99 = [], [], []
    for report in sorted(p.glob('round-*.json')):
        prefix = report.with_suffix('')
        times.append(tuple(map(int, prefix.with_suffix('.times').read_text().split())))
        data = json.loads(report.read_text())
        for job in data['jobs']:
            if job['error'] or job['read']['io_bytes'] != expected or job['write']['io_bytes'] != expected:
                raise ValueError(f'{report}: incomplete verification or fio errors')
            for direction in ('read', 'write'):
                value = float(job[direction]['clat_ns']['percentile']['99.000000'])
                if not isfinite(value) or value <= 0:
                    raise ValueError(f'{report}: invalid p99')
                p99.append(value)
        logs = list(p.glob(prefix.name + '_iops.*.log'))
        if not logs:
            raise ValueError(f'{report}: missing IOPS samples')
        for log in logs:
            for row in csv.reader(log.open()):
                rate = float(row[1])
                if not isfinite(rate) or rate < 0:
                    raise ValueError(f'{log}: invalid completion rate')
                if rate > 0:
                    samples.append(int(row[0]))
    if not times or not samples or elapsed < 600:
        raise ValueError(f'{p}: measured duration {elapsed:.3f}s is shorter than 600s or no samples')
    return {'path': str(p), 'device': dev, 'seed': seed, 'size': size, 'elapsed_seconds': elapsed, 'start': min(t[0] for t in times),
            'end': max(t[1] for t in times), 'samples': samples, 'p99_ns_max': max(p99)}


def report(paths):
    results = [campaign(p) for p in paths]
    if results[0]['device'] == results[1]['device'] or results[0]['seed'] == results[1]['seed']:
        raise ValueError('campaigns must use distinct devices and seeds')
    lo, hi = max(r['start'] for r in results), min(r['end'] for r in results)
    # Only complete wall-clock seconds inside the overlap count. A conservative sample
    # check also rejects >1.1s between nonzero samples, including round/verify transitions.
    first, last = (lo + 999) // 1000, hi // 1000
    if last - first < 600:
        raise ValueError(f'measured concurrent interval is {(hi-lo)/1000:.3f}s; need 600 complete seconds')
    for r in results:
        samples = sorted(set(r.pop('samples')))
        buckets = {t // 1000 for t in samples}
        missing = [sec for sec in range(first + 1, last + 1) if sec not in buckets]
        interior = [t for t in samples if (first - 1) * 1000 <= t <= (last + 1) * 1000]
        if missing or any(b - a > 1100 for a, b in zip(interior, interior[1:])):
            raise ValueError(f"{r['path']}: empty second or completion gap (first missing {missing[:3]})")
    return {'concurrent_seconds': last - first, 'volumes': results}


if __name__ == '__main__':
    try:
        if len(sys.argv) != 3:
            raise ValueError('usage: multi-volume-report.py VOLUME1_DIR VOLUME2_DIR')
        print(json.dumps(report(sys.argv[1:]), indent=2))
    except (ValueError, KeyError, OSError, TypeError) as e:
        sys.exit(f'FAIL: {e}')
