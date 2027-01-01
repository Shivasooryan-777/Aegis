# The metrics page: added delay, and counters checked

Measured on 2026-12-29 on one laptop, against a **simulated** LLM provider. AEGIS now counts what it decides and shows it at `/metrics` (for monitoring tools) and `/status` (for people). This report shows what that costs in time, and whether the counters are right.

## 1. Summary

**What got worse, or was not shown**

- **The p95 of the long conversations was higher in all four parts with the new version:** 4.088, 2.763, 2.430 and 2.031 ms, against 1.865 ms for the old version on the same day. Three of the four are also above the highest published value, 2.295 ms. The cause was not found (section 3).
- **No page was read at the very moment AEGIS was busy with a request.** The reads came every 3 s and the requests at fixed times, so they missed each other every time, by at least 63 ms. The plan did not foresee this. The test shows the delay while a page is open, but not what a read does to a request that it meets.
- **A conversation close to 1 MiB was not measured again.** It took 27.035 ms at p95 with the earlier version.
- **In the seed 101 run, batch and one healthy agent got slightly less done than in the earlier trial:** 48 batch items against 50, and 14 turns against 15. One run cannot show why.

**Verdicts, by the limits fixed before the first part**

| Limit | Result | Verdict |
|---|---|---|
| Target 7: p95 under 5 ms in every new part | 1.615, 4.088, 2.763, 2.430, 2.031 and 1.779 ms | **met** in all 6 |
| Median at most 0.5 ms above the old part of the same size | -0.083, -0.042, -0.003, +0.006, +0.026 and -0.013 ms | **met** in all 6 |

So by these limits, no noticeable delay was added. The highest p95, 4.088 ms, is much closer to the limit of 5 ms than any published part was.

**Which number belongs to which version**

| Version | Program (SHA-256) | p95 of the 6 parts |
|---|---|---|
| Earlier, in `COMPARISON.md` | `bin/aegis-published.exe`, `727187862f07...` | 1.618 to 2.295 ms |
| **In the repo now** | `bin/aegis.exe`, `c3b2f2324873...` | **1.615 to 4.088 ms** |

**The published "1.6 to 2.3 ms" must not be used for the version in the repo now. Its number is 1.6 to 4.1 ms.** A fresh build of today's source gives exactly the program that was measured.

**The counters were right in all 7 runs of the new version.** Every counter was equal to the log, and the calls were equal to the provider's own records.

## 2. Conditions

- **Laptop:** Asus TUF A15, Windows 11, Go 1.27.5, plugged in from start to end, battery saver off. The battery was charging, from 35% to 72%.
- **Method, sizes and rules:** those of `COMPARISON.md`. The load generator, simulated provider, load and settings (`scenarios/aegis-budget-30.json`) are byte for byte the published ones. The runner checked this before each run.
- **Order:** fixed before the first part, with 60 s of pause before each run. The old version ran in between, so that both were measured on the same day.
- **Reading the pages:** `/status/data` and `/metrics`, every 3 s, in the new parts. The old version has no pages.
- **Valid** meant the published rules and, for new parts, at least 30 looks at the pages, none of them failed, and counters equal to the log.
- **All 9 runs are listed here. All 9 were valid and none was repeated.**

| Run | Started (UTC) | Valid | Battery, before and after | Provider off its rules | Calls logged / counted / missing |
|---|---|---|---|---|---|
| delay-new-short-1 | 2026-12-29 16:58:03 | true | 35%, 38% | 0.09 to 2.08 ms | 220 / 220 / 0 |
| delay-new-long-1 | 2026-12-29 17:00:55 | true | 38%, 43% | 0.11 to 1.49 ms | 55 / 55 / 0 |
| delay-old-short | 2026-12-29 17:03:47 | true | 43%, 48% | 0.08 to 1.43 ms | 220 / 220 / 0 |
| delay-new-long-2 | 2026-12-29 17:06:38 | true | 48%, 52% | 0.20 to 1.26 ms | 55 / 55 / 0 |
| delay-new-long-3 | 2026-12-29 17:09:30 | true | 53%, 57% | 0.20 to 1.42 ms | 55 / 55 / 0 |
| delay-old-long | 2026-12-29 17:12:21 | true | 57%, 61% | 0.19 to 1.24 ms | 55 / 55 / 0 |
| delay-new-long-4 | 2026-12-29 17:15:12 | true | 61%, 65% | 0.24 to 1.37 ms | 55 / 55 / 0 |
| delay-new-short-2 | 2026-12-29 17:18:03 | true | 65%, 68% | 0.10 to 1.58 ms | 220 / 220 / 0 |
| trial-seed101 | 2026-12-29 17:21:24 | true | 70%, 72% | 0.08 to 1.40 ms | 443 / 443 / 0 |

## 3. The delay, part by part

Client time minus the time the provider measured for itself, as in `COMPARISON.md`. "Direct" goes straight to the provider, and nothing is subtracted for it. Short is chat with 300 tokens in. Long is the longest conversation in the load, about 1,542 tokens.

| Part | Way | Requests | Median | p95 | Slowest | p95 under 5 ms | Median against the old part |
|---|---|---|---|---|---|---|---|
| delay-new-short-1 | direct | 220 | 0.589 ms | 0.909 ms | 1.634 ms | - | - |
| delay-new-short-1 | aegis | 220 | 1.197 ms | 1.615 ms | 6.637 ms | met | -0.083 ms, met |
| delay-new-long-1 | direct | 55 | 0.678 ms | 0.873 ms | 3.428 ms | - | - |
| delay-new-long-1 | aegis | 55 | 1.478 ms | 4.088 ms | 4.907 ms | met | -0.042 ms, met |
| delay-old-short | direct | 220 | 0.597 ms | 0.854 ms | 1.659 ms | - | - |
| delay-old-short | aegis | 220 | 1.280 ms | 1.996 ms | 9.300 ms | - | - |
| delay-new-long-2 | direct | 55 | 0.634 ms | 0.967 ms | 1.189 ms | - | - |
| delay-new-long-2 | aegis | 55 | 1.518 ms | 2.763 ms | 6.091 ms | met | -0.003 ms, met |
| delay-new-long-3 | direct | 55 | 0.665 ms | 0.964 ms | 1.113 ms | - | - |
| delay-new-long-3 | aegis | 55 | 1.527 ms | 2.430 ms | 7.735 ms | met | +0.006 ms, met |
| delay-old-long | direct | 55 | 0.656 ms | 0.986 ms | 1.333 ms | - | - |
| delay-old-long | aegis | 55 | 1.521 ms | 1.865 ms | 5.458 ms | - | - |
| delay-new-long-4 | direct | 55 | 0.638 ms | 1.008 ms | 1.742 ms | - | - |
| delay-new-long-4 | aegis | 55 | 1.547 ms | 2.031 ms | 4.845 ms | met | +0.026 ms, met |
| delay-new-short-2 | direct | 220 | 0.614 ms | 0.844 ms | 1.264 ms | - | - |
| delay-new-short-2 | aegis | 220 | 1.267 ms | 1.779 ms | 7.049 ms | met | -0.013 ms, met |

- **The p95 of a long part is its third-slowest request,** because it has only 55. A few slow requests decide it:

| Part | Slowest | Second | Third, which is the p95 |
|---|---|---|---|
| delay-new-long-1 | 4.907 ms | 4.308 ms | 4.088 ms |
| delay-new-long-2 | 6.091 ms | 5.359 ms | 2.763 ms |
| delay-new-long-3 | 7.735 ms | 3.756 ms | 2.430 ms |
| delay-new-long-4 | 4.845 ms | 4.194 ms | 2.031 ms |
| delay-old-long | 5.458 ms | 1.903 ms | 1.865 ms |

- **The typical request did not get slower.** All medians are within 0.1 ms of the old part. In the short parts the p95 was lower than in the old part: 1.615 and 1.779 against 1.996 ms.
- **The old long part was a fast one.** Its p95 is below all four published long parts (1.916, 2.087, 2.295 and 2.074 ms). So part of the difference may be chance. One old part of each size is too little to tell.
- **Single requests did take longer than 5 ms:** 5 of the 660 through the new version, as in the published parts, also 5 of 660. Today's old parts had 4 of 275.
- **The page reads do not explain the slow requests.** The nearest read was at least 98 ms away from the start or end of any long request. These distances are worked out from the 3 s rhythm and the times in the log, because the moment of each read was not saved.

**What this test cannot show**

- **It cannot separate the metrics from the two fixes of 2026-12-28** (errors inside a 200, and the reason why a connection failed). The new version has all three and the old one has none, so every difference belongs to them together.
- **It cannot show what happens when a read meets a request** (section 1).
- Six new parts and two old ones on one laptop and one evening are few.

## 4. The pages during the parts

| Run | Looks | Failed | Slowest read | Rows in `/metrics` | Counters equal the log |
|---|---|---|---|---|---|
| delay-new-short-1 | 37 | 0 | 3.05 ms | 419 | yes |
| delay-new-long-1 | 37 | 0 | 1.69 ms | 419 | yes |
| delay-new-long-2 | 37 | 0 | 2.20 ms | 419 | yes |
| delay-new-long-3 | 37 | 0 | 2.10 ms | 419 | yes |
| delay-new-long-4 | 37 | 0 | 3.95 ms | 419 | yes |
| delay-new-short-2 | 37 | 0 | 6.72 ms | 419 | yes |

In the trial the runner did not read the pages during the traffic. It read `/metrics` once at the end: 419 rows, equal to the log.

## 5. The seed 101 run

**This run proves nothing new about the targets.** It is one run with one seed, and that seed was already used when the settings were chosen. The proof for the targets is in `COMPARISON.md`, with seeds 1, 2 and 3. This run checks that the whole program still works with the metrics in it, and that the counters are right under mixed traffic.

**The two columns are not a fair comparison.** The earlier trial ran on **battery** and with an older version of AEGIS. This one was plugged in.

| Target | What | Limit | 2026-12-26, on battery | 2026-12-29, plugged in |
|---|---|---|---|---|
| 1 | Chat p95 | - | 2.503 s | 2.416 s |
| 1 | Against chat alone, 1.951 s (2026-12-23) | at most 2x | 1.283x | 1.238x |
| 2 | Chat refused (429, 503, 504), outside 70 to 100 s | 0 | 0 | 0 |
| 4 | Calls over the budget of 30 | 0 | 0 | 0 |
| 5 | Requests after 5 identical tool calls | 0 | 0 | 0 |
| 6 | Repeats divided by originals | at most 10% | 7.0% | 7.0% |
| 8 | Batch share of the leftover room | at least 50% | 67.4% | 65.5% |
| 8 | Longest batch gap | at most 15 s | 5.088 s | 5.053 s |

- **While the provider was failing and just after (70 to 100 s), 26 of 65 chat requests were refused** because of the limit on repeats, and 2 failed. 32 got an answer and 5 left. In the earlier trial it was 27 refused, 3 failed, 31 answered and 4 left. Target 2 does not count these 30 s.
- Not checked here: target 3 (its comparison needs a run with cancellation off) and target 4 for tokens, which `COMPARISON.md` reports as missed in some cases.

**Counters against the provider's own records, all 443 calls**

| Priority | Answer | AEGIS's counters | Provider's records |
|---|---|---|---|
| interactive | 2xx | 181 | 181 |
| interactive | 5xx | 55 | 55 |
| interactive | no answer | 16 | 16 |
| agent | 2xx | 64 | 64 |
| agent | 5xx | 8 | 8 |
| batch | 2xx | 72 | 72 |
| batch | 5xx | 40 | 40 |
| batch | no answer | 7 | 7 |

The 528 requests ended in 6 of the 21 possible ways: 403 forwarded, 77 `retry_limit`, 43 left, 2 `run_budget`, 2 `run_budget_reserved` and 1 `loop_detected`. The other ways are covered by tests only.

## 6. What the counting itself costs

Measured alone on 2026-12-28 with small benchmarks, not in the runs above:

| What | Result |
|---|---|
| Counting one request | about 0.24 microseconds, no new memory |
| Making the text of `/metrics` | about 0.14 ms |
| Looking at the queue, 200 requests waiting | 0.055 to 0.066 microseconds, without the token budget and the breaker |
| Memory for all counters | 23,840 bytes, the same with any amount of traffic |
| Rows in `/metrics` | 415 with no tenant named in the settings, 615 at most |

The first figure is far smaller than the differences between two parts in section 3. So counting alone is not expected to explain them. This was not tested on its own.

## 7. Files

- `results/metrics/run-<name>.json`: one record for each run, with its validity, hashes, power, page reads and AEGIS's log summary.
- `results/metrics/2026*.json`: what the load generator measured, with the delay of every single request.
- The tables come from `bin\compare.exe metrics tables`. The slowest requests, the counts over 5 ms and the distances to the page reads were worked out from the saved files.
- The provider's raw records, AEGIS's logs and the last `/metrics` of each run are in `.cache/compare-metrics/`, which is not in Git.
- The earlier trial is `results/runs/20261226-062258-full-trial-all-seed101.json`.
