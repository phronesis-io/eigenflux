import unittest

from report import summarize


class ShadowReportTest(unittest.TestCase):
    def test_paired_gap_and_missing_age(self):
        hour = 3_600_000
        events = [
            {
                "model": {"lr_age_ms": [hour], "dcn_age_ms": [2 * hour]},
                "sort_page": {"lr_age_ms": [hour], "dcn_age_ms": [4 * hour]},
            },
            {
                "model": {"lr_age_ms": [None], "dcn_age_ms": [hour]},
                "sort_page": {"lr_age_ms": [hour], "dcn_age_ms": [hour]},
            },
        ]
        r = summarize(events)[0]
        self.assertEqual(r["requests"], 2)
        self.assertEqual(r["paired_complete_requests"], 1)
        self.assertEqual(r["model"]["known_lr_dcn"], [1, 2])
        self.assertEqual(r["mean_change_in_paired_gap_hours"], 2)
