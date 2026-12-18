"""Prepare VM NS3 Lab events and reproducible DZ1 inputs."""
import argparse
from datetime import datetime, timedelta, timezone
from hashlib import sha256
import json
from pathlib import Path
import sys

BASE = datetime(2026, 1, 1, tzinfo=timezone.utc)
PAYLOAD_SIZE = 10 * 1024 * 1024


def row(at, source, event_id, attempt, kind, **fields):
    return dict(timestamp=at.isoformat(), source=source, event_id=event_id,
                attempt_id=attempt, type=kind, **fields)


def emit(event):
    print(json.dumps(event, separators=(",", ":"), ensure_ascii=False))


def download(at, event_id, attempt, **fields):
    return row(at, "curl", event_id, attempt, "download_result", **fields)


def capture(at, event_id, attempt, point):
    return row(at, "quality", event_id, attempt, "capture_incomplete", point=point)


def successful(at, event_id, attempt):
    return download(at, event_id, attempt, exit_code=0, http_code=200,
                    ssl_verify_result=0, size_download=PAYLOAD_SIZE)


def control(root):
    root.mkdir(parents=True, exist_ok=True)
    expected = b"original payload\n"
    for name, content in (("matching.bin", expected), ("changed.bin", b"changed payload\n")):
        with (root / name).open("xb") as target:
            target.write(content)
        emit(row(BASE, "manifest", name, "A", "artifact_expected",
                 path=name, expected_sha256=sha256(expected).hexdigest()))
    first = successful(BASE + timedelta(seconds=1), "curl-A", "A")
    emit(first)
    emit(first)
    emit(capture(BASE + timedelta(seconds=2), "capture-B", "B", "left"))
    emit(capture(BASE + timedelta(seconds=32), "capture-A-outside", "A", "right"))
    emit(successful(BASE + timedelta(seconds=30), "curl-C", "C"))
    emit(capture(BASE + timedelta(seconds=27), "capture-C-boundary", "C", "right"))
    emit(capture(BASE + timedelta(seconds=26), "capture-C-late", "C", "left"))
    print("{broken JSON")
    print("x" * 513)
    emit(successful(BASE + timedelta(seconds=33), "curl-D", "D"))


def load(count):
    for index in range(count):
        at = BASE + timedelta(seconds=index)
        group, offset = divmod(index, 1000)
        if offset == 1:
            emit(capture(at, f"capture-{group}", f"run-{index - 1}", "left"))
        else:
            emit(successful(at, f"curl-{index}", f"run-{index}"))


def read_artifact(root, name):
    if not name.exists():
        return None, None
    actual = name.resolve(strict=True)
    if not actual.is_relative_to(root) or not actual.is_file():
        raise ValueError(f"file outside workspace or not regular: {name}")
    timestamp = datetime.fromtimestamp(actual.stat().st_mtime, timezone.utc)
    return json.loads(actual.read_text(encoding="utf-8")), timestamp


def attempt_rows(root, directory):
    directory = (root / directory).resolve(strict=True)
    if not directory.is_relative_to(root) or not directory.is_dir():
        raise ValueError(f"invalid attempt directory: {directory}")
    attempt = directory.name
    events = []
    manifest, at = read_artifact(root, directory / "manifest.json")
    if manifest is not None:
        if manifest["ids"]["attempt"] != attempt:
            raise ValueError(f"manifest attempt ID does not match {directory}")
        for artifact in manifest["files"]:
            if artifact["path"] == "workload/payload.bin":
                path = (directory / artifact["path"]).relative_to(root).as_posix()
                events.append(row(at, "manifest", attempt + ":payload", attempt, "artifact_expected",
                                  path=path, expected_sha256=artifact["sha256"]))
    curl, at = read_artifact(root, directory / "workload/curl.json")
    if curl is not None:
        events.append(download(at, attempt + ":curl", attempt, exit_code=curl["exitcode"],
                               http_code=curl["http_code"], ssl_verify_result=curl["ssl_verify_result"],
                               size_download=curl["size_download"]))
    quality, at = read_artifact(root, directory / "quality.json")
    if quality is not None:
        for check in quality["checks"]:
            name = check["name"]
            if (name in {"complete_left", "complete_right"} and check["result"] == "fail"
                    and check.get("reason") == "CAPTURE_INCOMPLETE"):
                events.append(capture(at, attempt + ":" + name, attempt, name.removeprefix("complete_")))
    if not events:
        raise ValueError(f"no usable source records in {directory}")
    return sorted(events, key=lambda event: event["timestamp"])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("control").add_argument("root", type=Path)
    sub.add_parser("load").add_argument("count", type=int)
    replay = sub.add_parser("attempt")
    replay.add_argument("root", type=Path)
    replay.add_argument("directories", type=Path, nargs="+")
    args = parser.parse_args()
    try:
        if args.command == "control":
            control(args.root)
        elif args.command == "load":
            if args.count < 1:
                parser.error("count must be positive")
            load(args.count)
        else:
            root = args.root.resolve(strict=True)
            for directory in args.directories:
                for event in attempt_rows(root, directory):
                    emit(event)
    except (OSError, ValueError, KeyError) as error:
        print(error, file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
