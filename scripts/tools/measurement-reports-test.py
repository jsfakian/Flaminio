#!/usr/bin/env python3
"""Golden measurement fixtures; never fio/bench/VM execution."""
import importlib.util
import json
from pathlib import Path
import tempfile
import sys
sys.dont_write_bytecode = True

root = Path(__file__).resolve().parent


def load(name):
    spec = importlib.util.spec_from_file_location(name, root / (name + '.py'))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


multi, ab = load('multi-volume-report'), load('bench-ab-report')
with tempfile.TemporaryDirectory(prefix='fl15-report-') as tmp:
    p = Path(tmp)
    dirs = [p/'one', p/'two']
    for i, d in enumerate(dirs):
        d.mkdir()
        (d/'settings').write_text(f'/dev/ublkb{i+2} {7410+i} 4M\n')
        (d/'start.monotonic').write_text('0')
        (d/'end.monotonic').write_text('610000000000')
        (d/'round-1.times').write_text('1000000 1610000\n')
        stat = {'io_bytes': 4*1024**2, 'clat_ns': {'percentile': {'99.000000': 123}}}
        (d/'round-1.json').write_text(json.dumps({'jobs': [{'error': 0, 'write': stat, 'read': stat}]}))
        (d/'round-1_iops.1.log').write_text(''.join(f'{t}, 100, 1, 0\n' for t in range(1000000, 1610001, 1000)))
    assert multi.report(dirs)['concurrent_seconds'] == 610
    for mutation in ('short', 'gap', 'zero', 'error', 'unverified', 'same-seed', 'same-device', 'nan-rate', 'inf-rate', 'negative-rate', 'nan-p99', 'missing-log'):
        d = dirs[1]
        backups = {f: f.read_text() for f in d.iterdir()}
        if mutation == 'short': (d/'end.monotonic').write_text('599000000000')
        if mutation == 'gap': (d/'round-1_iops.1.log').write_text(backups[d/'round-1_iops.1.log'].replace('1300000, 100, 1, 0\n', ''))
        if mutation == 'zero': (d/'round-1_iops.1.log').write_text(backups[d/'round-1_iops.1.log'].replace('1300000, 100, 1, 0\n', '1300000, 0, 1, 0\n'))
        if mutation in ('error', 'unverified'):
            data = json.loads(backups[d/'round-1.json'])
            if mutation == 'error': data['jobs'][0]['error'] = 5
            else: data['jobs'][0]['read'] = {**stat, 'io_bytes': 0}
            (d/'round-1.json').write_text(json.dumps(data))
        if mutation == 'same-seed': (d/'settings').write_text('/dev/ublkb3 7410 4M\n')
        if mutation == 'same-device': (d/'settings').write_text('/dev/ublkb2 7411 4M\n')
        if mutation.endswith('-rate'):
            value = {'nan-rate': 'nan', 'inf-rate': 'inf', 'negative-rate': '-1'}[mutation]
            (d/'round-1_iops.1.log').write_text(backups[d/'round-1_iops.1.log'].replace('1300000, 100,', f'1300000, {value},'))
        if mutation == 'nan-p99':
            data = json.loads(backups[d/'round-1.json']); data['jobs'][0]['read']['clat_ns']['percentile']['99.000000'] = float('nan')
            (d/'round-1.json').write_text(json.dumps(data))
        if mutation == 'missing-log': (d/'round-1_iops.1.log').unlink()
        try: multi.report(dirs)
        except ValueError: pass
        else: raise AssertionError(f'measurement accepted {mutation}')
        for f, text in backups.items(): f.write_text(text)
    runs = p/'runs.tsv'

    def series(job, raw, a, b):
        rows = ['rep\tside\tjob\tvalue\n']
        for side, values in [('raw', raw), ('A', a), ('B', b)]:
            rows += [f'{i}\t{side}\t{job}\t{v}\n' for i, v in enumerate(values, 1)]
        runs.write_text(''.join(rows))
        return ab.summarize(runs)[0]

    assert series('read-4k-qd1', [100]*3, [90]*3, [88]*3)['status'] == 'PASS'
    assert series('read-4k-qd1', [100]*3, [90]*3, [87]*3)['status'] == 'FAIL'
    assert series('write-4k-rf2', [100]*3, [90]*3, [86]*3)['status'] == 'PASS'
    assert series('write-4k-rf2', [100]*3, [90]*3, [85]*3)['status'] == 'FAIL'
    assert series('write-1m-rf1', [100]*3, [80]*3, [79]*3)['status'] == 'FAIL' # absolute #10 floor
    noisy = series('read-4k-qd1', [100, 100, 105], [90]*3, [90]*3)
    assert noisy['needs_extra'] and noisy['status'] == 'INCONCLUSIVE'
    noisy = series('read-4k-qd1', [100, 100, 105, 100], [90]*4, [90]*4)
    assert not noisy['needs_extra'] and noisy['status'] == 'INCONCLUSIVE'
    near = [100, 100, 101.51]
    assert series('read-4k-qd1', near, near, near)['needs_extra']
    near += [101.51]
    assert series('read-4k-qd1', near, near, near)['status'] == 'PASS'
    # Median ratios cancel raw drift; unmatched samples must fail.
    result = series('read-4k-qd1', [200]*3, [100]*3, [98]*3)
    assert result['share_A'] == .5 and result['share_B'] == .49
    runs.write_text(runs.read_text() + '4\tA\tread-4k-qd1\t100\n')
    try: ab.summarize(runs)
    except ValueError: pass
    else: raise AssertionError('unmatched repetitions accepted')
    for bad in ('0', '-1', 'nan', 'inf', '-inf', ''):
        series('read-4k-qd1', [100]*3, [90]*3, [90]*3)
        runs.write_text(runs.read_text().replace('1\traw\tread-4k-qd1\t100', f'1\traw\tread-4k-qd1\t{bad}'))
        try: ab.summarize(runs)
        except ValueError: pass
        else: raise AssertionError(f'invalid raw metric accepted: {bad}')
    series('read-4k-qd1', [100]*3, [90]*3, [90]*3)
    runs.write_text('\n'.join(l for l in runs.read_text().splitlines() if '\traw\t' not in l))
    try: ab.summarize(runs)
    except ValueError: pass
    else: raise AssertionError('missing raw reference accepted')
print('measurement-reports-test: duration, distinct data, gaps, verification, medians, bounds, extra repetition and inconclusive fixtures pass')
