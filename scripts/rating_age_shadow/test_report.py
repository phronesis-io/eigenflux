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

    def test_request_weighted_cluster_ratio_uses_full_paired_pages(self):
        def event(a, imp, lr, dcn):
            stage = {"lr_age_ms": lr, "dcn_age_ms": dcn}
            return {"agent_id": a, "impression_id": imp, "model": stage, "sort_page": stage}

        rows = [
            event("a", "1", [1] * 3, [8] * 3),
            event("a", "2", [1] * 3, [1] * 3),
            event("b", "3", [1] * 3, [1] * 3),
            event("c", "4", [0] * 3, [1] * 3),
            event("d", "5", [1], [1]),
            event("e", "6", [None] * 3, [1] * 3),
        ]
        result = summarize(rows + rows[:1])[0]["full_top_k_paired_geometric_age_ratio"]
        self.assertEqual((result["agents"], result["requests"]), (2, 3))
        self.assertAlmostEqual(result["model"]["ratio"], 2)
        self.assertAlmostEqual(result["model"]["agent_bootstrap_95"][1], 8**0.5)
        self.assertEqual(result["sort_page_over_model"]["agent_bootstrap_95"], [1, 1])
