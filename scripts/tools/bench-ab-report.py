#!/usr/bin/env python3
"""S12 medians of raw shares, spread gates and one extra repetition."""
import argparse
import csv
import json
from math import isfinite
from statistics import median
import sys

JOBS = {'read-4k-qd1', 'read-4k-qd32', 'read-1m-qd8', 'write-4k-rf1', 'write-4k-rf2', 'write-1m-rf1'}


def summarize(path, only=None, require_all=False):
    groups = {}
    with open(path) as f:
        for row in csv.DictReader(f, delimiter='\t'):
            if only and row['job'] != only:
                continue
            if row['job'] not in JOBS or row['rep'] not in ('1', '2', '3', '4'):
                raise ValueError('invalid job/repetition')
            value = float(row['value'])
            if not isfinite(value) or value <= 0 or row['side'] not in ('raw', 'A', 'B'):
                raise ValueError('invalid metric/side')
            key = (row['job'], row['side'])
            group = groups.setdefault(key, {})
            if row['rep'] in group:
                raise ValueError('duplicate repetition')
            group[row['rep']] = value
    results = []
    for job in sorted({k[0] for k in groups}):
        bound = 0.03 if job.startswith('read-') else 0.05
        stats = {}
        for side in ('raw', 'A', 'B'):
            values = list(groups.get((job, side), {}).values())
            if len(values) not in (3, 4):
                raise ValueError(f'{job}/{side}: need 3 or 4 repetitions')
            if set(groups[job, side]) != {str(i) for i in range(1, len(values)+1)}:
                raise ValueError(f'{job}/{side}: missing required repetition')
            med = median(values)
            stats[side] = {'median': med, 'spread': (max(values) - min(values)) / med, 'repetitions': len(values)}
        if not (groups[job, 'raw'].keys() == groups[job, 'A'].keys() == groups[job, 'B'].keys()):
            raise ValueError(f'{job}: unmatched repetitions')
        share_a, share_b = (stats[s]['median'] / stats['raw']['median'] for s in ('A', 'B'))
        noisy = any(2 * s['spread'] > bound for s in stats.values())
        status = 'INCONCLUSIVE' if noisy else ('PASS' if share_b >= share_a * (1-bound) else 'FAIL')
        if job == 'write-1m-rf1' and share_b < 0.8 and not noisy:
            status = 'FAIL'
        results.append({'job': job, 'bound': bound, 'sides': stats, 'share_A': share_a, 'share_B': share_b,
                        'status': status, 'needs_extra': noisy and stats['A']['repetitions'] == 3})
    if not results:
        raise ValueError('no measured jobs')
    if require_all and {r['job'] for r in results} != JOBS:
        raise ValueError('complete campaign requires all six S12 jobs')
    return results


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('file')
    parser.add_argument('--job')
    parser.add_argument('--needs-extra', action='store_true')
    args = parser.parse_args()
    try:
        result = summarize(args.file, args.job, require_all=not args.job)
        if args.needs_extra:
            sys.exit(0 if any(r['needs_extra'] for r in result) else 1)
        print(json.dumps(result, indent=2))
        sys.exit(1 if any(r['status'] != 'PASS' for r in result) else 0)
    except (ValueError, KeyError, OSError) as e:
        sys.exit(f'FAIL: {e}')
