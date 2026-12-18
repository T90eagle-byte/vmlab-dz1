#!/usr/bin/env python3
"""Summarize the ten measured iputils ping replies in each Appendix A.3 pair."""

import argparse
import csv
import re
import statistics
import sys
from decimal import Decimal, InvalidOperation
from pathlib import Path


EXPECTED_DELTA = Decimal("50")
PROPOSED_TOLERANCE = Decimal("10")
REPLY = re.compile(
    r"^\[[0-9]+\.[0-9]+\] [0-9]+ bytes from 10\.20\.20\.20: "
    r"icmp_seq=([0-9]+) ttl=[0-9]+ time=([0-9]+(?:\.[0-9]+)?) ms(.*)$"
)
SUMMARY = re.compile(r"^10 packets transmitted, 10 received, 0% packet loss(?:,|$)")


def read_block(directory):
    log = directory / "rtt.raw.log"
    if (directory / "ping.exit").read_text(encoding="ascii").strip() != "0":
        raise ValueError(f"{directory}: ping did not exit successfully")

    replies = []
    summary = False
    for line in log.read_text(encoding="utf-8").splitlines():
        match = REPLY.fullmatch(line)
        if match:
            if match[3].strip():
                raise ValueError(f"{log}: unexpected reply annotation: {match[3].strip()}")
            replies.append((int(match[1]), Decimal(match[2])))
        elif SUMMARY.match(line):
            summary = True

    if not summary or sorted(seq for seq, _ in replies) != list(range(1, 11)):
        raise ValueError(f"{log}: expected 10 unique replies, with ICMP sequence numbers 1-10")
    return replies


def describe_pair(directory):
    measurements = {delay: read_block(directory / str(delay)) for delay in (0, 25)}
    rtt = {delay: [rtt for _, rtt in replies] for delay, replies in measurements.items()}
    medians = {delay: statistics.median(values) for delay, values in rtt.items()}
    difference = medians[25] - medians[0]
    range_text = ", ".join(
        f"{delay} ms: n=10/10, median={medians[delay]} ms, range={min(values)}-{max(values)} ms"
        for delay, values in rtt.items()
    )
    print(f"{directory.name}: {range_text}, delta={difference} ms")
    return measurements, difference


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--csv", type=Path, required=True, help="new file for individual replies")
    parser.add_argument("pairs", type=Path, nargs="+", help="pair directories with 0/ and 25/")
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--calibrate", action="store_true", help="require three calibration pairs")
    mode.add_argument("--fixed-tolerance-ms", help="tolerance recorded in the passport")
    args = parser.parse_args()
    required = 3 if args.calibrate else 1
    paths = [path.resolve() for path in args.pairs]
    if len(paths) != required or len(set(paths)) != required:
        parser.error(f"provide {required} distinct pair directories")

    try:
        tolerance = PROPOSED_TOLERANCE if args.calibrate else Decimal(args.fixed_tolerance_ms)
    except InvalidOperation:
        parser.error("tolerance must be a decimal number")
    if not tolerance.is_finite() or tolerance < 0:
        parser.error("tolerance must be finite and nonnegative")

    try:
        results = [describe_pair(path) for path in paths]
        with args.csv.open("x", encoding="utf-8", newline="") as output:
            writer = csv.writer(output)
            writer.writerow(("pair", "delay_ms", "reply_order", "icmp_seq", "rtt_ms"))
            for number, (measurements, _) in enumerate(results, start=1):
                for delay, replies in measurements.items():
                    for order, (seq, rtt) in enumerate(replies, start=1):
                        writer.writerow((number, delay, order, seq, rtt))
    except (OSError, ValueError) as error:
        print(error, file=sys.stderr)
        return 2

    deltas = [delta for _, delta in results]
    if args.calibrate:
        print(f"Calibration deltas: {min(deltas)}-{max(deltas)} ms")
    acceptable = all(abs(delta - EXPECTED_DELTA) <= tolerance for delta in deltas)
    interval = f"{EXPECTED_DELTA - tolerance}-{EXPECTED_DELTA + tolerance} ms"
    print(f"{'Within' if acceptable else 'Outside'} the {interval} interval")
    return 0 if acceptable else 1


if __name__ == "__main__":
    sys.exit(main())
