import contextlib
import io
import unittest

from import_roster import audit_sql, parse_document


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
