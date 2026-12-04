"""Summarize one window of Sort and Feed JSON logs, one event per sampled request."""

import argparse
import json
import math
import random
import sys
from collections import defaultdict
from statistics import mean, median


def paired_age_ratios(events, k):
    """Use the same full, positive-age pairs at both stages; weight each request once."""
    clusters = defaultdict(list)
    seen = set()
    for e in events:
        agent, impression = e.get("agent_id"), e.get("impression_id")
        if not agent or str(agent) == "0" or not impression or (agent, impression) in seen:
            continue
        seen.add((agent, impression))
        logs = []
        for stage in ("model", "sort_page"):
            arms = [e[stage][arm][:k] for arm in ("lr_age_ms", "dcn_age_ms")]
            if any(len(a) != k or None in a or sum(a) <= 0 for a in arms):
                break
            logs.append(math.log(sum(arms[1]) / sum(arms[0])))
        if len(logs) == 2:
            clusters[agent].append(logs)
    totals = [(len(v), *map(sum, zip(*v))) for _, v in sorted(clusters.items())]
    n = sum(t[0] for t in totals)
    out = {"requests": n, "agents": len(totals)}
    if not n:
        return out

    def ratios(sample):
        count, model, page = map(sum, zip(*sample))
        return [math.exp(x / count) for x in (model, page, page - model)]

    point = ratios(totals)
    rng = random.Random(42)
    draws = (
        [ratios(rng.choices(totals, k=len(totals))) for _ in range(3000)] if len(totals) > 1 else []
    )
    for i, name in enumerate(("model", "sort_page", "sort_page_over_model")):
        values = sorted(row[i] for row in draws)
        out[name] = {
            "ratio": point[i],
            "agent_bootstrap_95": [values[74], values[2924]] if values else None,
        }
    return out


def summarize(events):
    rows = []
    for k in (3, 10):
        ages = {s: [[], []] for s in ("model", "sort_page")}
        paired = []
        slots = {s: [0, 0] for s in ages}
        for e in events:
            means = []
            for s in ages:
                arm_means = []
                for arm, name in enumerate(("lr_age_ms", "dcn_age_ms")):
                    positions = e[s][name][:k]
                    hours = [x / 3_600_000 for x in positions if x is not None]
                    slots[s][arm] += len(positions)
                    ages[s][arm].extend(hours)
                    if hours and len(hours) == len(positions):
                        arm_means.append(mean(hours))
                if len(arm_means) == 2 and len(e[s]["lr_age_ms"][:k]) == len(
                    e[s]["dcn_age_ms"][:k]
                ):
                    means.append(arm_means[1] - arm_means[0])
            if len(means) == 2:
                paired.append(means)
        row = {"k": k, "requests": len(events), "paired_complete_requests": len(paired)}
        for i, s in enumerate(ages):
            row[s] = {
                "slots_lr_dcn": slots[s],
                "known_lr_dcn": list(map(len, ages[s])),
                "pooled_p50_hours_lr_dcn": [median(a) if a else None for a in ages[s]],
                "mean_paired_request_gap_hours": mean(p[i] for p in paired) if paired else None,
            }
        row["mean_change_in_paired_gap_hours"] = mean(b - a for a, b in paired) if paired else None
        refresh = [e for e in events if e.get("delivered_dcn_age_ms") is not None]
        if refresh:
            delivered = [
                x / 3_600_000
                for e in refresh
                for x in e["delivered_dcn_age_ms"][:k]
                if x is not None
            ]
            row["actual_refresh"] = {
                "requests": len(refresh),
                "known": len(delivered),
                "slots": sum(len(e["delivered_dcn_age_ms"][:k]) for e in refresh),
                "pooled_p50_hours": median(delivered) if delivered else None,
                "different_age_sequence_from_sort": sum(
                    e["delivered_dcn_age_ms"][:k] != e["sort_page"]["dcn_age_ms"][:k]
                    for e in refresh
                ),
            }
        row["full_top_k_paired_geometric_age_ratio"] = paired_age_ratios(events, k)
        rows.append(row)
    return rows


def main(lines, pool_pages=False):
    groups = defaultdict(list)
    for line in lines:
        record = json.loads(line)
        if record.get("msg") == "rating_age_shadow_v1":
            e = record["shadow"]
            entry = "refresh" if e.get("delivered_dcn_age_ms") is not None else "recommendation"
            groups[
                e["lr_version"],
                e["dcn_version"],
                record.get("service", ""),
                "all" if pool_pages else entry,
                None if pool_pages else e["page_limit"],
            ].append(e)
    if not groups:
        raise SystemExit("no paired shadow events in this window")
    return [
        {
            "lr": lr,
            "dcn": dcn,
            "service": service,
            "entry": entry,
            "page_limit": limit,
            "top_k": summarize(events),
        }
        for (lr, dcn, service, entry, limit), events in sorted(groups.items())
    ]


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--pool-pages",
        action="store_true",
        help="combine page limits and entries within each model pair and service",
    )
    print(json.dumps(main(sys.stdin, parser.parse_args().pool_pages), indent=2, allow_nan=False))
