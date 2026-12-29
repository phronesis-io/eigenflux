"""Build a private Velora7 roster from lark-cli docs +fetch JSON."""
import argparse
import json
import os
from pathlib import Path
import re
import sys
import tempfile
import xml.etree.ElementTree as ET


def parse_document(export, excluded_slots=()):
    root = ET.fromstring("<doc>" + export["data"]["document"]["content"] + "</doc>")
    channels, owners, accounts = {}, [], set()
    for tr in root.findall(".//tbody/tr"):
        slot, url, name, account = ("".join(td.itertext()).strip() for td in tr)
        link = re.fullmatch(r"https://www\.eigenflux\.net/install\?ic=(EFI-[0-9a-zA-Z]{6})&utm_source=velora7", url)
        if not link or slot in channels or link[1] in channels.values():
            raise ValueError("unexpected link, duplicate code or duplicate slot")
        channels[slot] = link[1]
        # Even excluded slots must pass the complete channel/link audit.
        if slot in excluded_slots or (not name and not account):
            continue
        owner = {"slot": slot}
        if re.fullmatch(r"eigenflux#[a-zA-Z]{5}", account):
            owner["short_id"] = account.split("#")[1]
        elif re.fullmatch(r"[1-9][0-9]{0,18}", account) and int(account) < 2**63:
            owner["agent_id"] = account
        else:
            reason = "invalid" if account else "missing"
            print(f"{slot}: {reason} account ID, excluded", file=sys.stderr)
            continue
        if account in accounts:
            raise ValueError("duplicate account ID")
        accounts.add(account)
        owners.append(owner)
    if set(excluded_slots) - channels.keys():
        raise ValueError("unknown slot in roster exclusions")
    if set(channels) != {f"V{i:03}" for i in range(1, 201)} or not owners:
        raise ValueError("expected V001 through V200 and at least one account")
    return sorted(owners, key=lambda row: row["slot"]), channels


def audit_sql(owners, channels):
    # The input is restricted to validated ASCII slot, code and identity formats.
    rows = [dict(slot=slot, code=code) for slot, code in channels.items()]
    by_slot = {row["slot"]: row for row in owners}
    for row in rows:
        row.update(by_slot.get(row["slot"], {}))
    return f"""WITH checks AS (
    SELECT r.slot, ic.code IS NULL AS wrong_channel,
           (r.short_id IS NOT NULL OR r.agent_id IS NOT NULL) AND a.agent_id IS NULL AS unmatched,
           a.agent_id IS NOT NULL AND count(*) OVER (PARTITION BY a.agent_id) > 1 AS duplicate_owner
    FROM jsonb_to_recordset('{json.dumps(rows)}'::jsonb) AS r(slot text, code text, short_id text, agent_id bigint)
    LEFT JOIN invite_codes ic ON ic.name = 'bilibili_student_' || right(r.slot, 3)
      AND ic.kind = 'channel' AND ic.code = r.code
    LEFT JOIN agents a ON a.identity_state = 'active' AND (a.short_id = r.short_id OR a.agent_id = r.agent_id)
) SELECT * FROM checks WHERE wrong_channel OR unmatched OR duplicate_owner ORDER BY slot;
"""


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("source", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--audit-sql", type=Path, help="also generate a private read-only database check")
    parser.add_argument("--exclude-file", type=Path, help="private file with one excluded slot per line")
    args = parser.parse_args()
    paths = [p.resolve() for p in (args.source, args.output, args.audit_sql, args.exclude_file) if p]
    if len(set(paths)) != len(paths):
        parser.error("input and output files must be distinct")
    excluded = set()
    if args.exclude_file:
        excluded = {s.strip() for s in args.exclude_file.read_text(encoding="utf-8").splitlines() if s.strip()}
    owners, channels = parse_document(json.loads(args.source.read_text(encoding="utf-8")), excluded)
    outputs = {args.output: json.dumps(owners, indent=2) + "\n"}
    if args.audit_sql:
        outputs[args.audit_sql] = audit_sql(owners, channels)
    for path, content in outputs.items():
        with tempfile.NamedTemporaryFile(dir=path.parent, mode="w", delete=False, encoding="utf-8") as tmp:
            tmp.write(content)
        os.replace(tmp.name, path)
    print(f"{len(owners)} account IDs exported; run the private audit SQL against the target database before use")


if __name__ == "__main__":
    main()
