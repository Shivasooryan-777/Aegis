# Before and after: what AEGIS changes

**Note of 2027-01-01.** Later reports add to this one. [PLAINCAP.md](PLAINCAP.md): a cap on calls without "chat first" makes chat slower than no cap at all. [PROVIDERS.md](../docs/PROVIDERS.md): a small check with real providers. [METRICS.md](METRICS.md): the delay that the later version adds.

Measured on 2026-12-27 on one laptop, against a **simulated** LLM provider. The targets were agreed on 2026-12-23, before AEGIS had any controls (`docs/TARGETS.md`).

## 1. Summary

**What was tested.** An AI app often shares one provider limit between live chat users, a big batch job and AI agents. AEGIS is a small program that sits in between and decides who goes when. The same traffic was sent three times without AEGIS and three times with it. In each 2-minute run the provider also fails most calls for 20 seconds.

**What got better, in all three repetitions**

- **Chat stayed usable next to the other traffic.** 95% of answered chat requests took at most 2.534 to 3.087 s with AEGIS and 7.497 to 10.321 s without it. Chat with the provider to itself needs 1.939 to 2.002 s.
- **No chat user was turned away for lack of room** outside the bad period. Without AEGIS it was 11 to 15 of 157 to 165.
- **Runaway agents were stopped.** One stopped at its budget of 30 calls (without AEGIS: 30 calls over). A looping one was stopped after 5 identical tool calls (without: 46 to 51 more requests).
- **Far fewer repeated requests:** 6.8 to 7.0% of the originals, against 150.4 to 156.6%.
- **Healthy agents got a little more done:** 28 to 30 of 56 possible turns, against 24 to 26. That is still only about half of what they could finish at full speed.

**What got worse**

- **While the provider was failing and just after, fewer chat users got an answer:** 28 to 35 with AEGIS, 32 to 40 without, of 52 to 59. It was fewer in every repetition. AEGIS refuses most repeats then, to keep retries low.
- **The batch job got less done:** 46 to 54 items finished instead of 47 to 60, and a smaller share of the room in every repetition.
- **Chat is still slower than with the provider to itself:** 1.273 to 1.542 times at p95.
- **Every request takes a little longer:** 0.6 to 0.9 ms for normal ones and 18.2 ms for a very large one of 1 MiB (difference between the middle values).

**Which targets were missed.** 7 of the 8 targets are met. **Target 4 is met for calls but not for tokens.** In a separate test, an agent's *token* budget can be passed by up to 2.93 times its largest request when its input is badly underestimated. The runs could not show that.

**How far to trust this.** The provider is simulated, there are three repetitions, and everything ran on one laptop. One setting, the number of calls allowed at once, was chosen knowing how the simulated provider slows down. A real provider may behave differently. The runs compare all of AEGIS with nothing. They do not show how much a simple cap on calls would achieve alone. Section 5 suggests that the cap did most of the work for chat.

### All targets

"Met" means that every seed meets it. A seed fixes the random choices, so a run can be repeated with the same traffic.

| Target | With AEGIS, lowest to highest | Verdict | Does the run without AEGIS miss it? |
|---|---|---|---|
| 1. Chat p95 at most 2x chat alone | 1.273x to 1.542x | **met** | Yes, all seeds: 3.744x to 5.184x |
| 2. Chat turned away: 0 | 0 | **met** | Yes, all seeds: 11 to 15 |
| 3. Provider call cancelled within 1 s | 0.98 to 1.68 ms (longest) | **met** | Not the comparison made here. AEGIS with cancellation *off* misses it in all seeds: longest 1,654.81 to 3,469.74 ms (for chat, from about 1,520 ms) |
| 4. Agent budget, calls: 0 over | 0 | **met** | Yes, all seeds: 30 |
| 4. Agent budget, tokens: at most 1 largest request over | Up to 2.93 (test, not a run) | **missed when input is badly underestimated** | Not measured |
| 5. Requests after 5 identical tool calls: 0 | 0 | **met** | Yes, all seeds: 46 to 51 |
| 6. Repeats at most 10% | 6.8% to 7.0% | **met** | Yes, all seeds: 150.4% to 156.6% |
| 7. Delay added, p95 under 5 ms | 1.618 to 2.295 ms | **met** | Does not apply. The direct way is shown beside it |
| 8. Batch at least 50% of the leftover room, no gap over 15 s | 69.9% to 74.9%, longest gap 5.032 to 5.603 s | **met** | **No. Batch also meets it without AEGIS,** with a larger share. `docs/TARGETS.md` does not ask for a miss here: the target checks that AEGIS does not starve batch |

**Three kinds of statement in this report**

- **Measured:** real programs and real time, against the simulated provider. This is everything without another label.
- **Simulation or test:** AEGIS's code with fake time or made-up sizes. Always labelled.
- **Guess:** always marked as "suspected".

## 2. Conditions

- **Laptop:** Asus TUF A15, Windows 11, Go 1.27.5, plugged in from start to end, battery saver off. The battery was charging, from 41% to 96%.
- **Programs:** built once from commit `f49a10aefd49fb133eb1d4ee1612e55e67993ac5`. Each run started fresh copies. Their hashes are in every `run-*.json` file and are the same in all runs.
- **Load:** the frozen `scenarios/main.json`, hash `86dd5ab9...33f6715`, with seeds 1, 2 and 3. These seeds were not used to choose any setting. They were used for the earlier baseline without AEGIS.
- **AEGIS:** `scenarios/aegis-budget-30.json`, which is the defaults and one rule: a budget of 30 calls for one agent.

| Setting | Value |
|---|---|
| Calls in progress at once / of them kept for chat | 7 / 3 |
| Tokens a minute, after the 5% margin | 114,000 of 120,000 |
| Token stock / kept for chat | 9,500 / 4,000 |
| Limit on repeats, second try by AEGIS | On, 10% |
| Circuit breaker | Off |
| Cancellation when the client leaves | On |

- **Order:** changed from seed to seed, with 60 s of pause before each run. The breaker runs came after the others, on a laptop that had been working longer.
- **Rules for a valid run** were fixed before the runs. Chat started at most 0.006 s late (limit 0.1 s). No run was repeated.
- **All 22 runs are listed here, and all 22 were valid.**

| Run | Started (UTC) | Valid | Problems | Battery, before and after | Provider off its rules | Calls logged / counted / missing |
| --- | --- | --- | --- | --- | --- | --- |
| delay-short-1 | 2026-12-27 13:54:52 | true |  | 41%, 44% | 0.08 to 3.92 ms | 220 / 220 / 0 |
| delay-long-1 | 2026-12-27 13:57:44 | true |  | 45%, 48% | 0.14 to 1.36 ms | 55 / 55 / 0 |
| delay-long-2 | 2026-12-27 14:00:35 | true |  | 48%, 52% | 0.21 to 2.04 ms | 55 / 55 / 0 |
| seed1-chat | 2026-12-27 14:03:26 | true |  | 52%, 55% | 0.06 to 1.47 ms | - |
| seed1-without | 2026-12-27 14:06:24 | true |  | 55%, 59% | -1.18 to 0.72 ms | - |
| seed1-with | 2026-12-27 14:09:25 | true |  | 59%, 63% | 0.06 to 1.12 ms | 456 / 456 / 0 |
| seed1-cancel-off | 2026-12-27 14:12:27 | true |  | 63%, 67% | 0.07 to 46.20 ms | 443 / 443 / 0 |
| seed2-with | 2026-12-27 14:15:30 | true |  | 67%, 70% | 0.12 to 1.75 ms | 431 / 431 / 0 |
| seed2-chat | 2026-12-27 14:18:32 | true |  | 70%, 73% | -0.19 to 1.66 ms | - |
| seed2-cancel-off | 2026-12-27 14:21:29 | true |  | 73%, 76% | 0.07 to 1.28 ms | 430 / 430 / 0 |
| seed2-without | 2026-12-27 14:24:34 | true |  | 76%, 78% | -1.07 to 0.37 ms | - |
| seed3-without | 2026-12-27 14:27:35 | true |  | 78%, 81% | -1.14 to 0.48 ms | - |
| seed3-cancel-off | 2026-12-27 14:30:37 | true |  | 81%, 83% | 0.06 to 1.33 ms | 453 / 453 / 0 |
| seed3-chat | 2026-12-27 14:33:41 | true |  | 83%, 86% | 0.05 to 1.29 ms | - |
| seed3-with | 2026-12-27 14:36:39 | true |  | 86%, 88% | 0.06 to 4.60 ms | 468 / 468 / 0 |
| seed1-breaker | 2026-12-27 14:39:40 | true |  | 88%, 90% | 0.11 to 3.45 ms | 344 / 344 / 0 |
| seed2-breaker | 2026-12-27 14:42:42 | true |  | 90%, 91% | 0.08 to 16.98 ms | 337 / 337 / 0 |
| seed3-breaker | 2026-12-27 14:45:43 | true |  | 91%, 93% | 0.07 to 1.45 ms | 351 / 351 / 0 |
| delay-short-2 | 2026-12-27 14:48:45 | true |  | 93%, 94% | 0.09 to 1.20 ms | 220 / 220 / 0 |
| delay-long-3 | 2026-12-27 14:51:37 | true |  | 94%, 95% | 0.25 to 1.02 ms | 55 / 55 / 0 |
| delay-long-4 | 2026-12-27 14:54:28 | true |  | 95%, 96% | 0.29 to 1.81 ms | 55 / 55 / 0 |
| delay-large-1 | 2026-12-27 14:57:19 | true |  | 96%, 96% | 8.62 to 35.51 ms | 50 / 50 / 0 |

- "Provider off its rules" shows how far answers were from the time they should take. It stays below 5 ms except in three runs: `seed1-cancel-off` (46.20 ms), `seed2-breaker` (16.98 ms) and the 1 MiB extra (35.51 ms). The reason was not looked into. The usual runs with and without AEGIS are not among them.
- "Calls logged / counted / missing" compares AEGIS's log with the provider's count. They were equal in every run.

## 3. Targets

"Without" and "with" mean without and with AEGIS. The tables round to the nearest digit. Where that favours AEGIS, a row with two decimals was added.

### Target 1: live chat stays fast: met

|  | Seed 1 | Seed 2 | Seed 3 | Lowest to highest | Target |
| --- | --- | --- | --- | --- | --- |
| p95, chat alone | 1.991 s | 2.002 s | 1.939 s | 1.939 s to 2.002 s | - |
| p95, without | 10.321 s | 7.497 s | 7.556 s | 7.497 s to 10.321 s | - |
| p95, with | 2.534 s | 3.087 s | 2.658 s | 2.534 s to 3.087 s | - |
| Against chat alone, without | 5.184x | 3.744x | 3.897x | 3.744x to 5.184x | missed |
| Against chat alone, with | 1.273x | 1.542x | 1.371x | 1.273x to 1.542x | met |

The p95 counts answered requests. Requests without an answer are shown here, as the rules ask. These figures come from the run files.

| Chat outside 70 to 100 s, due before 105 s | Seed 1 | Seed 2 | Seed 3 |
|---|---|---|---|
| Planned | 161 | 157 | 165 |
| Without: answered / refused / failed / left | 129 / 15 / 0 / 17 | 138 / 11 / 0 / 8 | 137 / 13 / 0 / 15 |
| With: answered / refused / failed / left | 144 / 0 / 0 / 17 | 148 / 0 / 1 / 8 | 150 / 0 / 0 / 15 |
| Median, chat alone / without / with | 1.521 / 4.340 / 1.693 s | 1.561 / 4.458 / 1.843 s | 1.506 / 4.595 / 1.774 s |
| p95 if no answer counts as slowest, without | no answer | no answer | no answer |
| The same, with | 2.534 s | 3.151 s | 2.658 s |

### Target 2: live chat is not turned away: met

|  | Seed 1 | Seed 2 | Seed 3 | Lowest to highest | Target |
| --- | --- | --- | --- | --- | --- |
| Refused (429, 503, 504), without | 15 | 11 | 13 | 11 to 15 | missed |
| Refused (429, 503, 504), with | 0 | 0 | 0 | 0 to 0 | met |
| Beside it: planned, chat alone | 161 | 157 | 165 | 157 to 165 | - |
| Beside it: no answer for another reason, chat alone | 0 | 0 | 0 | - | - |
| The same after 105 s, chat alone | 0 | 0 | 0 | - | - |
| Beside it: planned, without | 161 | 157 | 165 | 157 to 165 | - |
| Beside it: no answer for another reason, without | 0 | 0 | 0 | - | - |
| The same after 105 s, without | cut off at the end of the run: 5 | cut off at the end of the run: 2 | cut off at the end of the run: 12 | - | - |
| Beside it: planned, with | 161 | 157 | 165 | 157 to 165 | - |
| Beside it: no answer for another reason, with | 0 | status 500: 1 | 0 | - | - |
| The same after 105 s, with | 0 | 0 | 0 | - | - |

**One chat user in seed 2 did fail with AEGIS.** The request was due at 68.75 s, just before the provider's bad period, and ended with the provider's error 500 after 5.487 s. The target counts refusals, so this is not one, and it was fixed beforehand that such cases are shown. Chat alone and the run without AEGIS had no failure of this kind outside the bad period in that seed.

From 70 to 100 s chat *was* refused with AEGIS. The target leaves that period out; section 4 shows it.

### Target 3: abandoned requests are cancelled: met

**This compares cancellation on with cancellation off, both inside AEGIS.** It is not AEGIS against no AEGIS: without AEGIS, the provider notices by itself that the client has left.

|  | Seed 1 | Seed 2 | Seed 3 | Lowest to highest | Target |
| --- | --- | --- | --- | --- | --- |
| Longest until the provider stopped, cancellation on | 0.98 ms | 1.21 ms | 1.68 ms | 0.98 ms to 1.68 ms | met |
| The same, cancellation off | 3469.74 ms | 1654.81 ms | 1709.76 ms | 1654.81 ms to 3469.74 ms | missed |
| Left in line but reached the provider, on | 0 | 0 | 0 | 0 to 0 | met |
| Left during a call, on | chat: 20 | chat: 12 | chat: 19 | - | - |
| Median, on | 0.44 ms | 0.80 ms | 0.59 ms | 0.44 ms to 0.80 ms | - |
| Over 1 s, on | 0 | 0 | 0 | 0 to 0 | - |
| Left in line, on | 13 | 10 | 7 | 7 to 13 | - |
| Left during a call, off | batch: 1, chat: 18 | chat: 13 | chat: 19 | - | - |
| Median, off | 897.07 ms | 916.83 ms | 784.96 ms | 784.96 ms to 916.83 ms | - |
| Over 1 s, off | 7 | 6 | 5 | 5 to 7 | - |
| Left in line, off | 14 | 9 | 7 | 7 to 14 | - |

- **It covers chat.** With cancellation on, every client that left during a call was a chat client. With it off there was also 1 batch client. No agent left.
- **The 3,469.74 ms in seed 1 belong to that batch client,** whose answers are longer. For chat alone the longest in that run was about 1,520 ms, worked out from the run files. So chat misses the 1 s with cancellation off in every seed too, but by less.
- Freed capacity is what this shows. A real provider may still bill a cancelled answer.

### Target 4: an agent stops at its budget: calls met, tokens missed in some cases

|  | Seed 1 | Seed 2 | Seed 3 | Lowest to highest | Target |
| --- | --- | --- | --- | --- | --- |
| Calls over the budget of 30, without | 30 | 30 | 30 | 30 to 30 | missed |
| Calls over the budget of 30, with | 0 | 0 | 0 | 0 to 0 | met |

**Tokens: a test, not a run.** The load cannot show this, because the simulated provider counts input the way AEGIS estimates it. `TestTokensOverTheRunBudget` was run again on 2026-12-27. It uses made-up sizes: 4 calls at once, an estimate of 1,000 tokens in and 100 out. Each cell shows tokens over the budget, and in brackets how many times the largest request that is. The target allows 1.

| Real input, times the estimate | Estimate never raised | Raised, same text throughout | Raised, the 4 calls at the start use up the budget | Raised, text changes near the end |
|---|---|---|---|---|
| 1 | 0 | 0 | 0 | 0 |
| 1.33 | 1,300 (0.91) | 330 (0.23) | 1,320 (0.92) | 1,320 (0.92) |
| 2 | 4,000 (**1.90, missed**) | 1,000 (0.48) | 4,000 (**1.90, missed**) | 4,000 (**1.90, missed**) |
| 4 | 12,000 (**2.93, missed**) | 3,000 (0.73) | 12,000 (**2.93, missed**) | 12,000 (**2.93, missed**) |

AEGIS raises its estimate when it learns that it was too low, so the three columns on the right apply. **Verdict for tokens: missed when input is badly underestimated.**

### Target 5: a looping agent is caught early: met

|  | Seed 1 | Seed 2 | Seed 3 | Lowest to highest | Target |
| --- | --- | --- | --- | --- | --- |
| Requests after 5 identical tool calls, without | 47 | 51 | 46 | 46 to 51 | missed |
| Requests after 5 identical tool calls, with | 0 | 0 | 0 | 0 to 0 | met |

No healthy agent was told to stop (section 4).

### Target 6: retries don't pile up: met

|  | Seed 1 | Seed 2 | Seed 3 | Lowest to highest | Target |
| --- | --- | --- | --- | --- | --- |
| Repeats divided by originals, without | 153.7% | 156.6% | 150.4% | 150.4% to 156.6% | missed |
| Repeats divided by originals, with | 7.0% | 6.9% | 6.8% | 6.8% to 7.0% | met |
| By AEGIS / by apps, without | 0 / 1961 | 0 / 2040 | 0 / 1905 | - | - |
| From 70 to 100 s, without | 175.3% | 175.0% | 171.1% | 171.1% to 175.3% | - |
| Agent turns begun again, without | 32 | 29 | 26 | 26 to 32 | - |
| By AEGIS / by apps, with | 20 / 10 | 18 / 10 | 17 / 13 | - | - |
| From 70 to 100 s, with | 22.2% | 24.1% | 22.6% | 22.2% to 24.1% | - |
| Agent turns begun again, with | 4 | 5 | 5 | 4 to 5 | - |

| From the provider's records | Seed 1 | Seed 2 | Seed 3 |
|---|---|---|---|
| Repeats / originals, with | 30 / 426 | 28 / 403 | 30 / 438 |
| With two decimals | 7.04% | 6.95% | 6.85% |
| If agent turns begun again counted as repeats | 8.06% | 8.29% | 8.08% |

- **From 70 to 100 s the share is above 10%.** The target covers the whole run.
- Chat alone, without AEGIS, also passes 10% (17.60%, 18.30% and 16.25%), because of the bad period. So the provider's failures cause part of the miss without AEGIS.
- The limit works for apps that mark their retries, as the OpenAI SDK does. The test traffic does. Unmarked retries are not covered.

### Target 7: AEGIS adds little delay: met

Client time minus the time the provider measured for itself. Nothing is subtracted for the direct way, and nothing is left out as warm-up. Requests never had to wait, and all checks were on. The clock moved in steps of 0.0001 ms.

| Part | Way | Requests | Median | p95 | Slowest | Connections opened | Target |
| --- | --- | --- | --- | --- | --- | --- | --- |
| delay-short-1: chat, 300 tokens in | direct | 220 | 0.594 ms | 0.755 ms | 2.062 ms | 2 | - |
| delay-short-1: chat, 300 tokens in | aegis | 220 | 1.216 ms | 1.618 ms | 4.243 ms | 2 | met |
| delay-long-1: the longest conversation in the load, about 1,542 tokens | direct | 55 | 0.678 ms | 0.937 ms | 1.231 ms | 1 | - |
| delay-long-1: the longest conversation in the load, about 1,542 tokens | aegis | 55 | 1.470 ms | 1.916 ms | 5.090 ms | 1 | met |
| delay-long-2: the longest conversation in the load, about 1,542 tokens | direct | 55 | 0.822 ms | 0.978 ms | 1.041 ms | 1 | - |
| delay-long-2: the longest conversation in the load, about 1,542 tokens | aegis | 55 | 1.719 ms | 2.087 ms | 4.458 ms | 1 | met |
| delay-short-2: chat, 300 tokens in | direct | 220 | 0.603 ms | 0.880 ms | 1.598 ms | 2 | - |
| delay-short-2: chat, 300 tokens in | aegis | 220 | 1.291 ms | 1.705 ms | 7.453 ms | 2 | met |
| delay-long-3: the longest conversation in the load, about 1,542 tokens | direct | 55 | 0.682 ms | 0.907 ms | 0.939 ms | 1 | - |
| delay-long-3: the longest conversation in the load, about 1,542 tokens | aegis | 55 | 1.564 ms | 2.295 ms | 8.238 ms | 1 | met |
| delay-long-4: the longest conversation in the load, about 1,542 tokens | direct | 55 | 0.673 ms | 0.995 ms | 1.115 ms | 1 | - |
| delay-long-4: the longest conversation in the load, about 1,542 tokens | aegis | 55 | 1.524 ms | 2.074 ms | 21.233 ms | 1 | met |
| delay-large-1: a conversation close to 1 MiB, with raised token limits; an extra without a target | direct | 50 | 0.708 ms | 1.504 ms | 1.986 ms | 1 | - |
| delay-large-1: a conversation close to 1 MiB, with raised token limits; an extra without a target | aegis | 50 | 18.948 ms | 27.035 ms | 56.797 ms | 1 | - |

- **Single requests did take longer than 5 ms:** 5 of the 660 through AEGIS in the short and long parts. The slowest took 21.233 ms.
- In all four long parts, the slowest request through AEGIS was the one that opened the connection.
- **A conversation close to 1 MiB takes far longer than 5 ms.** It has no target and needed raised token limits.

### Target 8: batch still makes progress: met

|  | Seed 1 | Seed 2 | Seed 3 | Lowest to highest | Target |
| --- | --- | --- | --- | --- | --- |
| Share of the leftover room, without | 84.9% | 93.5% | 75.0% | 75.0% to 93.5% | met |
| Share of the leftover room, with | 69.9% | 74.9% | 72.2% | 69.9% to 74.9% | met |
| Longest gap, without | 12.427 s | 12.528 s | 12.124 s | 12.124 s to 12.528 s | met |
| Longest gap, with | 5.032 s | 5.603 s | 5.133 s | 5.032 s to 5.603 s | met |

| Share with AEGIS, two decimals | Seed 1 | Seed 2 | Seed 3 |
|---|---|---|---|
| From the provider's records | 69.88% | 74.91% | 72.24% |

The bad period (70 to 100 s) is left out, as the target says. Batch had a smaller share with AEGIS in every seed, but shorter gaps.

## 4. What got worse, and what did not

|  | Seed 1 | Seed 2 | Seed 3 | Lowest to highest | Target |
| --- | --- | --- | --- | --- | --- |
| Chat answered, 70 to 100 s, chat alone | 43 of 59 | 35 of 52 | 41 of 53 | 35 of 52 to 43 of 59 | - |
| Chat answered, 70 to 100 s, without | 40 of 59 | 32 of 52 | 34 of 53 | 32 of 52 to 40 of 59 | - |
| Chat answered, 70 to 100 s, with | 35 of 59 | 28 of 52 | 31 of 53 | 28 of 52 to 35 of 59 | - |
| Chat p95 there, answered, chat alone | 3.965 s | 4.025 s | 4.056 s | 3.965 s to 4.056 s | - |
| Chat p95 there, answered, without | 14.035 s | 11.127 s | 12.808 s | 11.127 s to 14.035 s | - |
| Chat p95 there, answered, with | 3.335 s | 3.677 s | 3.463 s | 3.335 s to 3.677 s | - |
| Batch share, without | 84.9% | 93.5% | 75.0% | 75.0% to 93.5% | - |
| Batch share, with | 69.9% | 74.9% | 72.2% | 69.9% to 74.9% | - |
| Batch requests finished, without | 54 | 60 | 47 | 47 to 60 | - |
| Batch requests finished, with | 50 | 54 | 46 | 46 to 54 | - |
| Healthy agents, turns of 56, without | 24 | 26 | 25 | 24 to 26 | - |
| Healthy agents, turns of 56, with | 30 | 28 | 30 | 28 to 30 | - |
| Healthy agents told to stop, with | 0 | 0 | 0 | 0 to 0 | - |
| Attempts sent, without | 3237 | 3343 | 3172 | 3172 to 3343 | - |
| Attempts sent, with | 548 | 509 | 562 | 509 to 562 | - |
| Attempts that reached the provider, without | 3237 | 3343 | 3172 | 3172 to 3343 | - |
| Attempts that reached the provider, with | 456 | 431 | 468 | 431 to 468 | - |

Attempts that reached the provider include the second tries sent by AEGIS itself. Attempts sent counts the apps' tries only.

**Chat from 70 to 100 s, how it ended** (from the run files)

| | Seed 1 | Seed 2 | Seed 3 |
|---|---|---|---|
| Planned | 59 | 52 | 53 |
| Without: answered / failed / refused / left | 40 / 10 / 4 / 5 | 32 / 6 / 9 / 5 | 34 / 7 / 8 / 4 |
| With: answered / failed / refused / left | 35 / 1 / 19 / 4 | 28 / 1 / 18 / 5 | 31 / 4 / 16 / 2 |

- **Fewer chat answers in that period, in every seed.** This is the price of the limit on repeats: 16 to 19 chat users were refused where another try might have worked. Those who got an answer got it sooner (p95 3.335 to 3.677 s against 11.127 to 14.035 s).
- **Batch:** a smaller share and fewer finished items in every seed.
- **Chat against chat alone:** the median is 1.113 to 1.181 times as long, the p95 1.273 to 1.542 times.
- **Not worse:** healthy agents finished more turns (28 to 30 against 24 to 26, of 56), and none was told to stop.

## 5. What did the work

|  | Seed 1 | Seed 2 | Seed 3 | Lowest to highest | Target |
| --- | --- | --- | --- | --- | --- |
| Waited for a place | 2379.4 s (332 requests) | 2519.9 s (310 requests) | 2393.2 s (345 requests) | 2379.4 s (332 requests) to 2519.9 s (310 requests) | - |
| Waited for tokens | 104.9 s (78 requests) | 37.4 s (32 requests) | 104.1 s (65 requests) | 37.4 s (32 requests) to 104.9 s (78 requests) | - |
| Waited for a pause after a 429 | 0.0 s (0 requests) | 0.0 s (0 requests) | 0.0 s (0 requests) | 0.0 s (0 requests) to 0.0 s (0 requests) | - |
| Refused: exceeds_token_limit | 0 | 0 | 0 | 0 to 0 | - |
| Refused: deadline | 0 | 0 | 0 | 0 to 0 | - |
| Refused: provider_timeout | 0 | 0 | 0 | 0 to 0 | - |
| Refused: queue_full | 0 | 0 | 0 | 0 to 0 | - |
| Refused: retry_limit | 78 | 63 | 82 | 63 to 82 | - |
| Refused: run_budget | 2 | 2 | 2 | 2 to 2 | - |
| Refused: run_budget_reserved | 1 | 2 | 1 | 1 to 2 | - |
| Refused: loop_detected | 1 | 1 | 1 | 1 to 1 | - |
| Overdue turns | 2 | 4 | 1 | 1 to 4 | - |
| Pushed out of a full line | 0 | 0 | 0 | 0 to 0 | - |
| Second tries sent | 20 | 18 | 17 | 17 to 20 | - |
| Internal errors | 0 | 0 | 0 | 0 to 0 | - |

- **The cap on calls in progress did nearly all the work for chat in the earlier trials.** These runs point the same way: requests waited 2,379.4 to 2,519.9 s for a place and 37.4 to 104.9 s for tokens, all added up. No run switched single parts off, so the exact share of each part is not measured.
- **The token budget** made batch, and in two seeds a few agent calls, wait. Chat never waited for tokens. The provider never answered 429 to AEGIS.
- **Overdue turns** acted 1 to 4 times in a run.
- **Never acted here, so tests alone cover them:** the pause after a 429, refusals with 413 (needs too many tokens) and 504 (deadline, provider timeout), a full queue, and pushing a request out of a full line.

## 6. How the settings were chosen

- **3 places kept for chat:** chosen with one trial each of 3 and 4, seed 101, and a rule fixed before the runs. With 4, batch got 50.4% of the leftover room; with 3 it got 70.2%.
- **A cap of 7 calls at once: chosen knowing how the simulated provider slows down.** It gives full speed to 7 answers and slows down above that. With a real provider the user has to find a good value, and results may then differ from these.
- **The budget of 30** was given to one agent by a rule, by the start of its run ID, because all agents share a tenant. The default is 100 calls.
- **The limit on repeats and its values** were chosen in simulation with seeds 100 to 159 and confirmed with 200 to 259.

## 7. The circuit breaker: off by default

A circuit breaker stops calls for a while when the provider keeps failing.

**Why it is off.** Variants were compared **in simulation**, 120 seeds, with rules fixed before the numbers. With the breaker on, 27 of 120 seeds missed target 1, 2, 6 or 8. With the default, none did. The rule used at the start of that comparison counted no healthy agents, so a second rule was made before the default was tested. `docs/DESIGN.md` section 3.7 has it all.

**Three extra runs with the breaker on.** They are not part of the targets and do not change the default.

|  | Seed 1 | Seed 2 | Seed 3 | Lowest to highest | Target |
| --- | --- | --- | --- | --- | --- |
| Chat p95 against chat alone, off | 1.273x | 1.542x | 1.371x | 1.273x to 1.542x | - |
| Chat p95 against chat alone, on | 1.836x | 1.695x | 1.877x | 1.695x to 1.877x | - |
| Chat refused, counted part, off | 0 | 0 | 0 | 0 to 0 | - |
| Chat refused, counted part, on | 0 | 1 | 0 | 0 to 1 | - |
| Repeats divided by originals, off | 7.0% | 6.9% | 6.8% | 6.8% to 7.0% | - |
| Repeats divided by originals, on | 1.8% | 1.5% | 2.6% | 1.5% to 2.6% | - |
| Batch share, off | 69.9% | 74.9% | 72.2% | 69.9% to 74.9% | - |
| Batch share, on | 76.1% | 76.8% | 69.6% | 69.6% to 76.8% | - |
| Longest batch gap, off | 5.032 s | 5.603 s | 5.133 s | 5.032 s to 5.603 s | - |
| Longest batch gap, on | 5.796 s | 5.752 s | 5.554 s | 5.554 s to 5.796 s | - |
| Chat answered, 70 to 100 s, off | 35 of 59 | 28 of 52 | 31 of 53 | 28 of 52 to 35 of 59 | - |
| Chat answered, 70 to 100 s, on | 34 of 59 | 25 of 52 | 35 of 53 | 25 of 52 to 35 of 53 | - |
| Healthy agents, turns of 56, off | 30 | 28 | 30 | 28 to 30 | - |
| Healthy agents, turns of 56, on | 28 | 28 | 25 | 25 to 28 | - |
| Healthy agents told to stop, off | 0 | 0 | 0 | 0 to 0 | - |
| Healthy agents told to stop, on | 0 | 0 | 0 | 0 to 0 | - |
| Calls while the provider failed, 70 to 90 s, off | 128 | 117 | 130 | 117 to 130 | - |
| Calls while the provider failed, 70 to 90 s, on | 23 | 22 | 21 | 21 to 23 | - |

**The breaker did better**

- **Far fewer calls to a failing provider:** 21 to 23 against 117 to 130. The default sends 5.3 to 6.2 times as many.
- **Fewer repeats,** in every seed.
- **A larger batch share** in seeds 1 and 2.
- **More chat answers from 70 to 100 s in seed 3** (35 against 31).

**The breaker did worse**

- **Slower chat in every seed.** It still meets target 1, with less to spare. In every seed, the slowest counted chat came from 100 to 105 s, just after the bad period. Suspected, as in the simulation: chat that was refused comes back all together.
- **It misses target 2:** 1 chat request in seed 2 was refused outside the bad period. It is the same request that failed with a 500 under the default. That user got no answer either way.
- **Much slower chat from 70 to 100 s:** p95 14.457, 12.717 and 13.282 s, against 3.335, 3.677 and 3.463 s (from the run files).
- **Fewer chat answers from 70 to 100 s** in seeds 1 and 2, fewer healthy agent turns in seeds 1 and 3, a smaller batch share in seed 3, and longer batch gaps in every seed.

The simulated provider does not get worse from extra calls. A real one might, and then the breaker may be worth switching on. That was not tested.

## 8. Known limits

- **The provider is simulated.** It refills its limit continuously, charges tokens up front and slows down in a fixed way. It has not been compared with a real one yet.
- **Three seeds are few,** and each was run once with each setting. Even the same seed and settings vary: before 70 s the breaker makes no difference, yet chat p95 there was 2.553 s in one run of seed 1 and 2.856 s in the other.
- **One laptop** ran the apps, AEGIS and the provider together.
- **Token budgets** can be passed when input is badly underestimated (target 4).
- **The 15 s limit for batch can be passed** with one batch request at a time and clients that leave: up to 16.50 s **in simulation**. With 26 workers it was 12.34 s, also in simulation.
- **The healthy agents' requests stay just below the size where target 8 was thought to be at risk.** Larger ones were tested in simulation, not in these runs.
- **Labels are trusted.** An agent without a run ID has no run budget, and an app can call itself chat.

## 9. Against the earlier baseline

`results/BASELINE.md` was measured on 2026-12-24 **on battery**, before AEGIS had any controls. It is unchanged. "Agrees" was fixed before these runs: the same verdict, and chat alone within 5%.

|  | Seed | First baseline | Now | Agrees |
| --- | --- | --- | --- | --- |
| Chat alone, p95 (within 5%) | 1 | 1.992 s | 1.991 s | yes |
| Chat alone, p95 (within 5%) | 2 | 2.004 s | 2.002 s | yes |
| Chat alone, p95 (within 5%) | 3 | 1.939 s | 1.939 s | yes |
| Target 1: Against chat alone, without | 1 | 4.526x | 5.184x | yes |
| Target 1: Against chat alone, without | 2 | 4.157x | 3.744x | yes |
| Target 1: Against chat alone, without | 3 | 4.391x | 3.897x | yes |
| Target 2: Refused (429, 503, 504), without | 1 | 12 | 15 | yes |
| Target 2: Refused (429, 503, 504), without | 2 | 11 | 11 | yes |
| Target 2: Refused (429, 503, 504), without | 3 | 15 | 13 | yes |
| Target 4: Calls over the budget of 30, without | 1 | 43 | 30 | yes |
| Target 4: Calls over the budget of 30, without | 2 | 30 | 30 | yes |
| Target 4: Calls over the budget of 30, without | 3 | 30 | 30 | yes |
| Target 5: Requests after 5 identical tool calls, without | 1 | 44 | 47 | yes |
| Target 5: Requests after 5 identical tool calls, without | 2 | 44 | 51 | yes |
| Target 5: Requests after 5 identical tool calls, without | 3 | 41 | 46 | yes |
| Target 6: Repeats divided by originals, without | 1 | 151.0% | 153.7% | yes |
| Target 6: Repeats divided by originals, without | 2 | 152.1% | 156.6% | yes |
| Target 6: Repeats divided by originals, without | 3 | 148.9% | 150.4% | yes |
| Target 8: Share of the leftover room, without | 1 | 83.8% | 84.9% | yes |
| Target 8: Share of the leftover room, without | 2 | 88.2% | 93.5% | yes |
| Target 8: Share of the leftover room, without | 3 | 77.2% | 75.0% | yes |
| Target 8: Longest gap, without | 1 | 12.910 s | 12.427 s | yes |
| Target 8: Longest gap, without | 2 | 12.450 s | 12.528 s | yes |
| Target 8: Longest gap, without | 3 | 12.442 s | 12.124 s | yes |

**The runs agree,** but "yes" does not mean equal. In seed 1, chat without AEGIS was slower this time (5.184x against 4.526x) and the agent went less far over its budget (30 against 43).

## 10. Files

- `results/comparison/run-<name>.json`: one record for each run, with its validity, hashes, settings and AEGIS's log summary.
- `results/comparison/2026*.json`: what the load generator measured. `NOTES.md` has the commit.
- The tables come from `compare tables`. The provider's raw records and AEGIS's logs are in `.cache/compare/`, which is not in Git.
