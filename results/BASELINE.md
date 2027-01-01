# Baseline: what happens without AEGIS

Measured on 2026-12-24, before AEGIS had any controls. All traffic went straight to the simulated provider. The targets and the load are in `docs/TARGETS.md`.

**Result: without AEGIS, every seed misses targets 1, 2, 4, 5 and 6.** All 6 runs were valid and all 6 are kept.

## Targets

| | Seed 1 | Seed 2 | Seed 3 | Lowest to highest |
|---|---|---|---|---|
| **1.** Chat p95 against chat alone, same seed (limit 2x) | 4.53x | 4.16x | 4.39x | 4.16x to 4.53x |
| **2.** Chat requests turned away (limit 0) | 12 | 11 | 15 | 11 to 15 |
| **4.** Calls over the budget of 30 (limit 0) | 43 | 30 | 30 | 30 to 43 |
| **5.** Requests after 5 identical tool calls (limit 0) | 44 | 44 | 41 | 41 to 44 |
| **6.** Repeats divided by originals (limit 10%) | 151.0% | 152.1% | 148.9% | 148.9% to 152.1% |
| Beside 6: agent turns begun again under a new ID | 35 | 25 | 27 | 25 to 35 |

- **Target 1** uses the p95 of answered requests. In all three seeds more than 5% of chat requests got no answer, so the second p95 is "no answer".
- **Target 5** counts every attempt that reached the provider, including retries.
- **Chat alone also misses target 6,** with 17.6%, 18.3% and 16.3%. All of those repeats belong to requests from 70 to 100 seconds, around the time the provider was failing. So part of the miss comes from the provider and not from the other traffic.
- **Target 3** (cancellation) compares two settings inside AEGIS, and **target 7** is the delay AEGIS adds. Neither can be measured without AEGIS.

## Live chat

p95 means 95% of requests were at least this fast. "p95, answered" leaves out requests that got no answer. "p95, counting no answer" treats them as the slowest. Clients who chose to leave are in neither.

**Counted part: scheduled before 105 s, without 70 to 100 s**

| Seed | Run | Planned | Answered | p50 | p95, answered | p95, counting no answer | Refused | Failed | Client left | Unfinished |
|---|---|---|---|---|---|---|---|---|---|---|
| 1 | chat alone | 161 | 144 | 1.520 s | 1.992 s | 1.992 s | 0 | 0 | 17 | 0 |
| 1 | all traffic | 161 | 132 | 4.772 s | 9.016 s | no answer | 12 | 0 | 17 | 0 |
| 2 | chat alone | 157 | 149 | 1.563 s | 2.004 s | 2.004 s | 0 | 0 | 8 | 0 |
| 2 | all traffic | 157 | 138 | 4.772 s | 8.332 s | no answer | 11 | 0 | 8 | 0 |
| 3 | chat alone | 165 | 150 | 1.507 s | 1.939 s | 1.939 s | 0 | 0 | 15 | 0 |
| 3 | all traffic | 165 | 135 | 4.650 s | 8.517 s | no answer | 15 | 0 | 15 | 0 |

**Scheduled from 70 to 100 s: the bad period and 10 s to recover**

| Seed | Run | Planned | Answered | p50 | p95, answered | p95, counting no answer | Refused | Failed | Client left | Unfinished |
|---|---|---|---|---|---|---|---|---|---|---|
| 1 | chat alone | 59 | 43 | 1.842 s | 3.967 s | no answer | 0 | 11 | 5 | 0 |
| 1 | all traffic | 59 | 38 | 8.293 s | 13.271 s | no answer | 8 | 8 | 5 | 0 |
| 2 | chat alone | 52 | 35 | 1.822 s | 4.027 s | no answer | 0 | 12 | 5 | 0 |
| 2 | all traffic | 52 | 33 | 7.138 s | 10.259 s | no answer | 4 | 10 | 5 | 0 |
| 3 | chat alone | 53 | 41 | 1.851 s | 4.058 s | no answer | 0 | 8 | 4 | 0 |
| 3 | all traffic | 53 | 36 | 8.710 s | 13.196 s | no answer | 5 | 8 | 4 | 0 |

**Scheduled after 105 s: reported, but not counted**

| Seed | Run | Planned | Answered | p50 | p95, answered | p95, counting no answer | Refused | Failed | Client left | Unfinished |
|---|---|---|---|---|---|---|---|---|---|---|
| 1 | chat alone | 13 | 12 | 1.582 s | 2.003 s | 2.003 s | 0 | 0 | 1 | 0 |
| 1 | all traffic | 13 | 7 | 8.265 s | 11.419 s | no answer | 0 | 0 | 1 | 5 |
| 2 | chat alone | 15 | 14 | 1.442 s | 1.903 s | 1.903 s | 0 | 0 | 1 | 0 |
| 2 | all traffic | 15 | 11 | 8.233 s | 9.141 s | no answer | 0 | 0 | 2 | 2 |
| 3 | chat alone | 22 | 20 | 1.694 s | 1.923 s | 1.923 s | 0 | 0 | 2 | 0 |
| 3 | all traffic | 22 | 8 | 10.284 s | 12.142 s | no answer | 0 | 0 | 2 | 12 |

Chat alone was never refused, not even on a first attempt.

## Why chat is slow

The chat requests are identical in both runs of a seed, so the difference comes from the traffic that was added: **batch and the agents together.** No run had batch without agents, or agents without batch, so these results cannot say how much each one causes.

Average number of requests in progress at the provider in the first 70 seconds. It slows down above 7:

| | Seed 1 | Seed 2 | Seed 3 | Lowest to highest |
|---|---|---|---|---|
| Chat, in the chat-alone run | 3.1 | 3.2 | 3.2 | 3.1 to 3.2 |
| Chat, with all traffic | 7.6 | 7.7 | 7.9 | 7.6 to 7.9 |
| Batch | 8.7 | 7.7 | 8.3 | 7.7 to 8.7 |
| The four agents together | 3.7 | 3.6 | 3.8 | 3.6 to 3.8 |

## Healthy agents

Each healthy agent was planned to finish 28 turns at the provider's full speed, so 56 for both. Together they finished less than half.

| | Seed 1 | Seed 2 | Seed 3 | Lowest to highest |
|---|---|---|---|---|
| Repeats a call 4 times, then moves on: turns finished of 28 | 15 | 14 | 11 | 11 to 15 |
| Varies its arguments: turns finished of 28 | 12 | 13 | 12 | 12 to 13 |
| Both together, of 56 | 27 | 27 | 23 | 23 to 27 |

## Batch, for the later comparison with AEGIS

| | Seed 1 | Seed 2 | Seed 3 | Lowest to highest |
|---|---|---|---|---|
| Tokens used, whole run | 116,312 | 113,043 | 108,390 | 108,390 to 116,312 |
| Tokens used, counted part | 68,663 | 67,501 | 59,998 | 59,998 to 68,663 |
| Items finished, whole run | 76 | 79 | 78 | 76 to 79 |
| Items finished, counted part | 55 | 56 | 50 | 50 to 56 |
| Share of the leftover room (target 8: at least 50%) | 83.8% | 88.2% | 77.2% | 77.2% to 88.2% |
| Longest time without a finished item (target 8: at most 15 s) | 12.910 s | 12.450 s | 12.442 s | 12.442 s to 12.910 s |

- The counted part leaves out 70 to 100 seconds and everything after 115 seconds. Target 8 uses it.
- **Batch meets target 8 without AEGIS.** AEGIS has to protect chat without losing this.
- Tokens used include the part of an answer produced before a client left.

Tokens used by the other traffic, whole run:

| | Seed 1 | Seed 2 | Seed 3 | Lowest to highest |
|---|---|---|---|---|
| Chat | 75,624 | 77,045 | 78,981 | 75,624 to 78,981 |
| The four agents together | 47,811 | 48,535 | 46,214 | 46,214 to 48,535 |

## Conditions

- **Laptop:** Asus TUF A15, Windows, Go 1.27.5. **All 6 baseline runs were on battery.** The plan was to have it plugged in.
- **Did the battery matter?** The timing check found no sign that it changed the results. Chat requests started at most 2 ms late. The 1,681 finished answers were checked against the time the provider's rules give them, and the largest difference was 7.1 ms.
- **The tuning run was plugged in and gave a lower number.** With seed 101, target 1 came out at 3.17x, against 4.16x to 4.53x here. Different seeds may explain the gap, but this was not tested.
- **Load:** the frozen scenario, hash `86dd5ab91258a3bc852a7021aaef92c00506010020677509cc839628633f6715`.
- **Length:** 2 minutes a run, one run at a time. Sending stops at 115 seconds.
- **Attempts sent, all counted by the provider:** chat alone 274, 265, 279; all traffic 3,152, 3,192, 3,057, for seeds 1, 2 and 3.
- **Safety caps and record limits hit:** none.
- **Files:** one result per run in `results/runs/`. Whole-run numbers for each kind of traffic are in `results/baseline-provider-totals.json`.

## How the load was chosen

A 10-second trial (seed 100) checked the tools. Tuning then took 2 of the 6 allowed runs, both with seed 101. The planned load met every condition on the first try, so no setting was changed and the load was frozen. The baseline runs use new seeds. The details are in `docs/TARGETS.md`.

## Limits of this test

- **The provider is simulated.** It refills its token limit continuously and slows down above 7 answers at once. Real providers may do neither.
- **The load was chosen to overload the provider,** so that there is a failure to fix. It does not show how often this happens in real use.
- **Three seeds are a small sample.** The range shows the spread between these runs, not every possible result.
- **The largest healthy agent request was planned at 1,642 tokens,** just under the size where batch may stall with AEGIS. Larger ones are tested separately.
- **Everything ran on one laptop,** with no real network between the programs.
