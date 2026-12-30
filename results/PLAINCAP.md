# Is a plain cap on calls enough?

Measured on 2026-12-30 on one laptop, against a **simulated** LLM provider. Every run lasts 2 minutes, and the provider fails most calls from second 70 to 90.

**All 15 runs were made on battery. `COMPARISON.md` was measured plugged in.** The result files are labelled `full-trial` and not `comparison`, because the load generator refuses `comparison` on battery. The traffic is the same frozen load at full length.

## 1. The answer

**A plain cap in the order of arrival is not enough. A cap that lets chat go first gets a long way,** and it is better than AEGIS at some things.

"Chat first" is a cap of 7 calls at once with two lines: chat, then everyone else. It has no other rules.

**Where chat first is better than AEGIS, in all 3 seeds**

- **More chat users got an answer while the provider was failing and just after:** 34 to 46, against 27 to 32 with AEGIS. AEGIS refused 23 to 27 chat requests in that time and chat first refused none.
- **Batch got more done:** 72 to 79 items, against 48 to 54.

**Where the two are level:** neither turned chat away outside the bad period, and neither let an agent pass its limits. For chat first the second part is no achievement (section 3).

**Where AEGIS is better, in all 3 seeds**

- **Chat was faster:** p95 of 2.485 to 2.763 s, against 3.396 to 3.609 s. That is 1.259 to 1.387 times chat alone, against 1.704 to 1.839 times. Both meet the target of 2 times.
- **Fewer repeated requests:** 6.9 to 7.4% of the originals, against 28.3 to 32.6%. Chat first misses this target.
- **Healthy agents got about four times as much done:** 29 to 32 of 56 turns, against 7 to 8.
- **The longest gap without a finished batch item was shorter:** 4.508 to 5.560 s, against 6.182 to 6.830 s. Both meet the target of 15 s.

**So:** if you have only chat and batch, and can accept repeats, chat first is a simple choice that does well here. AEGIS is worth its extra parts if agents share the limit, or if repeats and runaway agents matter. Its price is less batch work and fewer answers to chat during an outage. This advice is a judgement: a load without agents was not run.

**The plain cap without an order makes chat worse than no proxy at all:** a p95 of 60.283 to 69.712 s against 9.785 to 10.465 s, and 42 to 53 chat requests of 134 to 149 without any answer.

## 2. All targets

| Variant | What it is |
|---|---|
| Chat alone | Chat has the provider to itself |
| No proxy | All traffic goes straight to the provider |
| Plain cap | At most 7 calls at once, the rest wait in the order of arrival |
| Chat first | The same cap, but waiting chat goes before everyone else |
| AEGIS | The program and settings of `METRICS.md`, also with a cap of 7 |

p95 means that 95% of the answered requests were at least this fast. "Met" means met in every seed.

| Target | Seed | Chat alone | No proxy | Plain cap | Chat first | AEGIS |
| --- | --- | --- | --- | --- | --- | --- |
| 1. Chat p95 against chat alone, at most 2x | 301 | - | 5.078x | 30.548x | 1.704x | 1.387x |
|  | 302 | - | 5.333x | 30.721x | 1.839x | 1.355x |
|  | 303 | - | 4.957x | 35.313x | 1.730x | 1.259x |
|  | **All** | - | **4.957 to 5.333x**, **missed** | **30.548 to 35.313x**, **missed** | **1.704 to 1.839x**, met | **1.259 to 1.387x**, met |
| 2. Chat turned away, 0 | 301 | 0 | 8 | 0 | 0 | 0 |
|  | 302 | 0 | 12 | 0 | 0 | 0 |
|  | 303 | 0 | 6 | 0 | 0 | 0 |
|  | **All** | **0** | **6 to 12**, **missed** | **0**, met | **0**, met | **0**, met |
| 4. Calls over the budget of 30, 0 | 301 | - | 30 | 0 | 0 | 0 |
|  | 302 | - | 30 | 2 | 0 | 0 |
|  | 303 | - | 30 | 0 | 0 | 0 |
|  | **All** | - | **30**, **missed** | **0 to 2**, **missed** | **0**, met | **0**, met |
| 5. Requests after 5 identical tool calls, 0 | 301 | - | 44 | 0 | 0 | 0 |
|  | 302 | - | 39 | 1 | 0 | 0 |
|  | 303 | - | 39 | 0 | 0 | 0 |
|  | **All** | - | **39 to 44**, **missed** | **0 to 1**, **missed** | **0**, met | **0**, met |
| 6. Repeats against originals, at most 10% | 301 | - | 145.6% | 31.1% | 32.6% | 6.9% |
|  | 302 | - | 147.1% | 28.2% | 28.3% | 7.4% |
|  | 303 | - | 148.9% | 30.0% | 29.4% | 7.0% |
|  | **All** | - | **145.6 to 148.9%**, **missed** | **28.2 to 31.1%**, **missed** | **28.3 to 32.6%**, **missed** | **6.9 to 7.4%**, met |
| 8. Batch share of the leftover room, at least 50% | 301 | - | 76.2% | 83.5% | 79.1% | 66.9% |
|  | 302 | - | 79.2% | 85.0% | 82.2% | 69.8% |
|  | 303 | - | 78.3% | 83.7% | 81.1% | 71.3% |
|  | **All** | - | **76.2 to 79.2%**, met | **83.5 to 85.0%**, met | **79.1 to 82.2%**, met | **66.9 to 71.3%**, met |
| 8. Longest gap without a finished batch item, at most 15 s | 301 | - | 13.086 s | 4.508 s | 6.830 s | 5.560 s |
|  | 302 | - | 11.893 s | 4.519 s | 6.182 s | 4.586 s |
|  | 303 | - | 13.532 s | 4.506 s | 6.362 s | 4.508 s |
|  | **All** | - | **11.893 to 13.532 s**, met | **4.506 to 4.519 s**, met | **6.182 to 6.830 s**, met | **4.508 to 5.560 s**, met |

- **Targets 3 (cancelling) and 7 (added delay) were not measured here.** See `COMPARISON.md` and `METRICS.md`.
- Target 4 is about calls here. These runs do not test the token part, which `COMPARISON.md` reports as missed when input is badly underestimated.
- Targets 1 and 2 leave out chat that was due from 70 to 100 s and after 105 s. This is the "counted part" below.

## 3. What the targets do not show

### People who were left waiting

Target 1 looks at answered requests, and target 2 at refused ones. **The plain cap refuses nobody and still leaves many people without an answer.** Its "met" for target 2 must not be read as good.

| Seeds 301 / 302 / 303 | Chat alone | No proxy | Plain cap | Chat first | AEGIS |
| --- | --- | --- | --- | --- | --- |
| Chat p95, answered requests | 1.992 / 1.962 / 1.974 s | 10.117 / 10.465 / 9.785 s | 60.865 / 60.283 / 69.712 s | 3.396 / 3.609 / 3.414 s | 2.763 / 2.659 / 2.485 s |
| Slowest answered chat, counted part | 2.206 / 2.003 / 2.102 s | 12.309 / 16.047 / 12.309 s | 67.815 / 67.776 / 71.061 s | 4.641 / 5.953 / 4.365 s | 5.327 / 3.373 / 2.754 s |
| Slowest answered chat, whole run | 4.421 / 5.016 / 4.203 s | 17.063 / 17.731 / 16.403 s | 67.815 / 67.776 / 71.061 s | 4.801 / 7.863 / 5.423 s | 5.327 / 5.003 / 3.663 s |
| Chat without an answer, counted part | 0 / 0 / 0 | 9 / 13 / 6 | 53 / 42 / 42 | 2 / 0 / 1 | 0 / 0 / 1 |
| Chat without an answer, 70 to 100 s | 19 / 19 / 17 | 19 / 16 / 24 | 53 / 56 / 61 | 19 / 17 / 15 | 24 / 30 / 29 |
| Chat without an answer, after 105 s | 0 / 0 / 0 | 15 / 9 / 11 | 23 / 14 / 23 | 0 / 0 / 0 | 0 / 0 / 0 |

Clients who left by themselves are not in these rows. The reasons, all seeds added up:

| Variant | Counted part | 70 to 100 s | After 105 s |
|---|---|---|---|
| Chat alone | none | failed with 500: 55 | none |
| No proxy | refused with 429: 26, failed with 500: 1, still waiting at the end: 1 | failed with 500: 40, refused with 429: 19 | still waiting at the end: 35 |
| Plain cap | **still waiting at the end: 117**, failed with 500: 20 | **still waiting at the end: 170** | still waiting at the end: 60 |
| Chat first | failed with 500: 3 | failed with 500: 51 | none |
| AEGIS | failed with 500: 1 | refused with 503 `retry_limit`: 77, failed with 500: 6 | none |

- With the plain cap, most of these people had not even reached the proxy. The app has 17 connections for chat, all were taken, and 66 of the 117 were waiting for one.
- **From 70 to 100 s more chat users were left without an answer with AEGIS than with chat first:** 24 to 30 against 15 to 19.
- The single slowest answered chat was not always better with AEGIS: with seed 301 it took 5.327 s, against 4.801 s with chat first.

### Targets 4 and 5 are met by slowness, not by a rule

The plain cap and chat first have no budget and no loop check.

- **With chat first the agents were too slow to reach a limit.** The agent with a budget of 30 made 21 to 24 calls before the run ended. The looping agent got to turn 4, and its limit applies from turn 6.
- **With the plain cap the agents got a little further, and with seed 302 both targets were missed:** 2 calls over the budget and 1 request after 5 identical tool calls.
- **With AEGIS both agents reached their limit and were stopped by it,** at turn 31 and turn 6, in every seed.

In a longer run, or with faster agents, nothing in chat first would stop them. That follows from its code and was not measured.

### The other figures

| Seeds 301 / 302 / 303 | Chat alone | No proxy | Plain cap | Chat first | AEGIS |
| --- | --- | --- | --- | --- | --- |
| Chat 70 to 100 s: answered | 34 / 37 / 44 | 34 / 40 / 37 | 0 / 0 / 0 | 34 / 39 / 46 | 31 / 27 / 32 |
| Chat 70 to 100 s: refused | 0 / 0 / 0 | 8 / 4 / 7 | 0 / 0 / 0 | 0 / 0 / 0 | 23 / 27 / 27 |
| Chat 70 to 100 s: failed | 19 / 19 / 17 | 11 / 12 / 17 | 0 / 0 / 0 | 19 / 17 / 15 | 1 / 3 / 2 |
| Chat 70 to 100 s: still waiting at the end | 0 / 0 / 0 | 0 / 0 / 0 | 53 / 56 / 61 | 0 / 0 / 0 | 0 / 0 / 0 |
| Chat 70 to 100 s: left by themselves | 3 / 4 / 6 | 3 / 4 / 6 | 3 / 4 / 6 | 3 / 4 / 6 | 1 / 3 / 6 |
| Batch items finished | - | 53 / 56 / 54 | 99 / 99 / 101 | 72 / 79 / 75 | 48 / 54 / 52 |
| Turns of the two healthy agents, of 56 | - | 23 / 26 / 25 | 10 / 14 / 12 | 7 / 7 / 8 | 29 / 31 / 32 |
| Calls that reached the provider | 280 / 268 / 292 | 2785 / 2760 / 2949 | 358 / 368 / 355 | 472 / 435 / 462 | 436 / 422 / 443 |
| 429 answers from the provider | 0 / 0 / 0 | 2278 / 2249 / 2425 | 0 / 0 / 0 | 0 / 0 / 0 | 0 / 0 / 0 |

- **Chat that failed from 70 to 100 s is lower with AEGIS because AEGIS refused those requests instead.** For the user both mean no answer.
- **Healthy agents had to wait behind batch in the other line.** The middle wait for a place was 14.05 to 20.29 s with chat first and 2.62 to 2.98 s with AEGIS, for agent calls that were sent.
- AEGIS and chat first sent about the same number of calls to the provider. AEGIS sent fewer repeats and more new requests.

## 4. The four pairs

The rule was fixed before the runs. "Better" or "worse" means so in all 3 seeds, and the two ranges do not even touch. Anything else is "no clear difference". Each column is seen from the variant named at its start.

|  | AEGIS against chat first | AEGIS against plain cap | Chat first against plain cap | Plain cap against no proxy |
| --- | --- | --- | --- | --- |
| 1. Chat p95 against chat alone | **better** | **better** | **better** | **worse** |
| 2. Chat refused (429, 503, 504) | no clear difference | no clear difference | no clear difference | **better** |
| 4. Calls over the budget of 30 | no clear difference | no clear difference | no clear difference | **better** |
| 5. Requests after 5 identical tool calls | no clear difference | no clear difference | no clear difference | **better** |
| 6. Repeats divided by originals | **better** | **better** | no clear difference | **better** |
| 8. Batch share of the leftover room | **worse** | **worse** | **worse** | **better** |
| 8. Longest batch gap | **better** | no clear difference | **worse** | **better** |
| Chat answered, 70 to 100 s | **worse** | **better** | **better** | **worse** |
| Chat refused, 70 to 100 s | **worse** | **worse** | no clear difference | **better** |
| Chat failed, 70 to 100 s | **better** | **worse** | **worse** | **better** |
| Batch requests finished | **worse** | **worse** | **worse** | **better** |
| Healthy agents, turns of 56 | **better** | **better** | **worse** | **worse** |
| 429 answers from the provider | no clear difference | no clear difference | no clear difference | **better** |

- **What a plain cap already gives, against no proxy:** no 429 answers, nobody refused, far fewer repeats (28.2 to 31.1% instead of 145.6 to 148.9%) and the most batch work of all variants. Chat and the healthy agents pay for it.
- **What the order of the line adds** (chat first against plain cap): chat p95 falls from more than 30 times chat alone to less than 2 times. Batch and healthy agents get less.
- **What the rest of AEGIS adds** (AEGIS against chat first): section 1. These parts were tested together: kept places, a line of its own for agents, fair sharing, the token budget, the run budget and loop check, the limit on repeats, and second tries.
- `COMPARISON.md` says that the cap did nearly all the work for chat in earlier trials. In those trials the line already had an order. **These runs show that the cap without an order does not do that work.** An order without a cap was not run.

## 5. The guesses

They were written into the program before any run, with the help of a rough model. 37 of 38 were right.

|  | Plain cap, guess | Plain cap, result | Chat first, guess | Chat first, result |
| --- | --- | --- | --- | --- |
| 1. Chat p95 against chat alone | 18 to 38x | 30.548x to 35.313x | 1.7 to 2.6x | 1.704x to 1.839x |
| 2. Chat refused (429, 503, 504) | 0 | 0 | 0 | 0 |
| 4. Calls over the budget of 30 | 0 to 2 | 0 to 2 | 0 | 0 |
| 5. Requests after 5 identical tool calls | 0 to 2 | 0 to 1 | 0 | 0 |
| 6. Repeats divided by originals | 25 to 45% | 28.2% to 31.1% | 20 to 35% | 28.3% to 32.6% |
| 8. Batch share of the leftover room | 80 to 87% | 83.5% to 85.0% | 78 to 85% | 79.1% to 82.2% |
| 8. Longest batch gap | 4 to 6 s | 4.506 s to 4.519 s | 4.5 to 8.5 s | 6.182 s to 6.830 s |
| Chat answered, 70 to 100 s | 0 | 0 | 26 to 47 | 34 to 46 |
| Chat refused, 70 to 100 s | 0 | 0 | 0 | 0 |
| Chat failed, 70 to 100 s | 0 | 0 | 8 to 22 | 15 to 19 |
| Chat left, 70 to 100 s | 2 to 13 | 3 to 6 | 3 to 11 | 3 to 6 |
| Batch requests finished | 95 to 105 | 99 to 101 | 64 to 82 | 72 to 79 |
| Healthy agents, turns of 56 | 8 to 12 | 10 to 14 **(wrong)** | 6 to 9 | 7 to 8 |
| Calls that reached the provider | 350 to 410 | 355 to 368 | 420 to 490 | 435 to 472 |
| 429 answers from the provider | 0 | 0 | 0 | 0 |
| Chat p95 | 35 to 75 s | 60.283 s to 69.712 s | 3.3 to 5.1 s | 3.396 s to 3.609 s |
| Slowest answered chat, counted part | 60 to 80 s | 67.776 s to 71.061 s | 4 to 6.5 s | 4.365 s to 5.953 s |
| Chat without an answer, counted part | 30 to 85 | 42 to 53 | 0 to 5 | 0 to 2 |
| Chat without an answer, 70 to 100 s | 46 to 63 | 53 to 61 | 8 to 22 | 15 to 19 |

- **Wrong:** healthy agents did better with the plain cap than expected, 14 turns with seed 302 against a guess of at most 12.
- **Close to the edge:** for chat first, target 1 came out at the good end, 1.704 to 1.839 times. The guess allowed up to 2.6.
- Many guesses were wide, so being right does not say much about the model.
- AEGIS had no guesses, because its published ranges are the ones to compare with.

## 6. Do the new seeds agree with `COMPARISON.md`?

**Yes by the rule that was fixed before: every target has the same verdict, and the p95 of chat alone is within 5% of the published range.** The rule is a loose one. Two ranges of the variant without a proxy do not overlap with the published ones.

|  | Published, seeds 1 to 3 | Now, seeds 301 to 303 | Agrees by the fixed rule | Do the ranges overlap? |
| --- | --- | --- | --- | --- |
| Chat alone, p95 (within 5% of the range) | 1.939 s to 2.002 s | 1.962 s to 1.992 s | yes | yes |
| No proxy, 1. Chat p95 against chat alone | 3.744x to 5.184x | 4.957x to 5.333x | yes | yes |
| No proxy, 2. Chat refused (429, 503, 504) | 11 to 15 | 6 to 12 | yes | yes |
| No proxy, 4. Calls over the budget of 30 | 30 | 30 | yes | yes |
| No proxy, 5. Requests after 5 identical tool calls | 46 to 51 | 39 to 44 | yes | **no** |
| No proxy, 6. Repeats divided by originals | 150.4% to 156.6% | 145.6% to 148.9% | yes | **no** |
| No proxy, 8. Batch share of the leftover room | 75.0% to 93.5% | 76.2% to 79.2% | yes | yes |
| No proxy, 8. Longest batch gap | 12.124 s to 12.528 s | 11.893 s to 13.532 s | yes | yes |
| AEGIS, 1. Chat p95 against chat alone | 1.273x to 1.542x | 1.259x to 1.387x | yes | yes |
| AEGIS, 2. Chat refused (429, 503, 504) | 0 | 0 | yes | yes |
| AEGIS, 4. Calls over the budget of 30 | 0 | 0 | yes | yes |
| AEGIS, 5. Requests after 5 identical tool calls | 0 | 0 | yes | yes |
| AEGIS, 6. Repeats divided by originals | 6.8% to 7.0% | 6.9% to 7.4% | yes | yes |
| AEGIS, 8. Batch share of the leftover room | 69.9% to 74.9% | 66.9% to 71.3% | yes | yes |
| AEGIS, 8. Longest batch gap | 5.032 s to 5.603 s | 4.508 s to 5.560 s | yes | yes |

- The conditions differ: battery now, plugged in then. These runs cannot tell whether a difference comes from that or from the seeds.
- The new values are not mixed with the published ranges, and those stay as they are.

**Why seeds 301 to 303.** The first idea was 4, 5 and 6. Before any run they turned out to have been used already: all three in a simulation of the scheduler, and 4 also in a test with the frozen load. 301 to 303 were found in no saved run, test or simulation.

## 7. Conditions

- **Laptop:** Asus TUF A15, Windows 11, Go 1.27.5, on battery from start to end (70% to 48%), battery saver off. The power was read before and after each run and once a second during it. The rule "on battery only" was decided on 2026-12-30, before the first run.
- **Runs:** 15 in a fixed order that changes from seed to seed, with a pause of 60 s before each. **All 15 were valid, and none was repeated.** Nothing was built, tuned or changed between them.
- **Load:** the frozen `scenarios/main.json`, hash `86dd5ab91258...`.
- **Programs:** `aegis.exe` `c3b2f2324873...` (the one measured in `METRICS.md`), `loadgen.exe` `d3a518dc08b5...`, `mockprovider.exe` `1c54471a2eee...`, `plaincap.exe` `6349147b2220...`. The hashes were checked before each run and are in every run record.
- **Timing:** the simulated provider was at most 14.49 ms off its own rules, and the load generator started a chat request at most about 27 ms late.
- **Files:** `results/plaincap/`. `bin/compare.exe plaincap tables` prints the figures again. Every figure was also worked out a second time from the raw result files, without that program.

## 8. Limits

- **The pairs show what the order of the line adds, and what the rest of AEGIS adds together. They do not show which part of AEGIS does it.**
- **The cap of 7 was chosen knowing how the simulated provider slows down.** It gives full speed to 7 answers. All three variants with a cap profit from that. With a real provider the user has to find a good number.
- **Three seeds, one laptop, a simulated provider.** Three seeds show a clear pattern but not how often it would fail.
- **The size of the plain cap's delay depends on this load:** how many connections each app has, how long batch answers are, and that a run ends after 2 minutes.
- **Chat first was given no protection against starving.** Batch and agents still made progress here. With more chat traffic they might not.
- **Processor speed on battery was not measured.** Chat alone was as fast as when plugged in, so there is no sign that it mattered.
