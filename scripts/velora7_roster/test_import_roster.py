import contextlib
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from import_roster import audit_sql, main, parse_document


def document(accounts, size=200):
    rows = []
    for i in range(1, size + 1):
        slot = f"V{i:03}"
        url = f"https://www.eigenflux.net/install?ic=EFI-{i:06}&amp;utm_source=velora7"
        nickname = "private" if i in accounts else ""
        rows.append(f'<tr><td><p>{slot}</p></td><td><p><a href="{url}">{url}</a></p></td>'
                    f'<td>{nickname}</td><td>{accounts.get(i, "")}</td></tr>')
    return {"data": {"document": {"content": "<table><tbody>" + "".join(rows) + "</tbody></table>"}}}


class ImportTests(unittest.TestCase):
    def test_private_fields_and_invalid_accounts(self):
        warnings = io.StringIO()
        with contextlib.redirect_stderr(warnings):
            owners, channels = parse_document(document({
                1: " eigenflux#AbCdE", 2: "eigenflux#abcde", 3: "", 4: "eigenflux#sixSIX",
                200: "901234567890123456",
            }))
        self.assertEqual(owners, [
            {"slot": "V001", "short_id": "AbCdE"},
            {"slot": "V002", "short_id": "abcde"},
            {"slot": "V200", "agent_id": "901234567890123456"},
        ])
        self.assertIn("V003: missing", warnings.getvalue())
        self.assertIn("V004: invalid", warnings.getvalue())
        self.assertNotIn("private", audit_sql(owners, channels))
        self.assertEqual(len(channels), 200)

    def test_rejects_partial_or_duplicate_rosters(self):
        for source in (document({1: "1"}, 199), document({1: "1", 2: "1"})):
            with self.assertRaises(ValueError):
                parse_document(source)

    def test_exclusions_survive_sheet_corrections_and_keep_all_links_auditable(self):
        with tempfile.TemporaryDirectory() as tmp:
            source, exclude, output, audit = (Path(tmp) / name for name in ("sheet", "excluded", "roster", "check"))
            exclude.write_text("V002\n  V006 \n\n")
            args = ["import_roster", str(source), str(output), "--exclude-file", str(exclude), "--audit-sql", str(audit)]
            for account in ("", "eigenflux#ABCDE"):
                source.write_text(json.dumps(document({2: account, 6: "1234", 9: "eigenflux#AbCdE"})))
                with patch("sys.argv", args), contextlib.redirect_stdout(io.StringIO()):
                    main()
                self.assertEqual(json.loads(output.read_text()), [{"slot": "V009", "short_id": "AbCdE"}])
                sql = audit.read_text()
                self.assertIn('"slot": "V002", "code": "EFI-000002"', sql)
                self.assertIn('"slot": "V006", "code": "EFI-000006"', sql)
                self.assertNotIn("ABCDE", sql)
                self.assertNotIn('"agent_id": "1234"', sql)
                self.assertEqual(sql.count('"slot":'), 200)

    def test_invalid_exclusion_or_empty_roster_fails_closed(self):
        for exclusions in ({"V201"}, {"v002"}, {"V001"}):
            with self.assertRaises(ValueError):
                parse_document(document({1: "1"}), exclusions)
        with self.assertRaises(ValueError):
            parse_document(document({1: "1"}, 199), {"V002"})
