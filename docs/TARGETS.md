# AEGIS: Targets

**Note of 2027-01-01.** The text below is as planned, before the results. In the end 22 runs were made instead of 12: the 12 planned ones, 3 with the circuit breaker on and 7 parts of the delay test. [COMPARISON.md](../results/COMPARISON.md) has the outcome: 7 of 8 targets met, and target 4 for calls but not for tokens.

Agreed on 2026-12-23. AEGIS is a small traffic controller that sits between an AI application and its LLM provider. This document records what it must achieve, how that is measured, and the test it is measured in.

## 1. Free-tier limits

Read from the official docs on 2026-12-23. No account or API key was used, so check your own account's page before any real call.

| Provider | Model | Requests per minute | Requests per day | Tokens per minute | Tokens per day |
|---|---|---|---|---|---|
| Groq | `openai/gpt-oss-20b`, `openai/gpt-oss-120b`, `qwen/qwen3.8-27b` | 10 | 100 | 8,000 | 200,000 |
| OpenRouter | Any model ending in `:free`, less than 10 credits ever bought | 20 | 50 | Not listed | Not listed |
| OpenRouter | Same, at least 10 credits bought | 20 | 1,000 | Not listed | Not listed |
| Gemini | Text models | Shown after login | Shown after login | Shown after login | Shown after login |

**Groq** ([rate limits](https://console.groq.com/docs/rate-limits))

- Limits apply to the whole organization.
- Going over returns 429 with a `retry-after` header.
- The page's note says the table shows Developer plan limits, but the numbers above sit under its "Free Plan Limits" tab. The Developer tab's numbers are far higher. Confirm on your [limits page](https://console.groq.com/settings/limits).

**OpenRouter** ([limits](https://openrouter.ai/docs/api/reference/limits.md))

- Limits apply to the whole account. More keys or accounts do not raise them.
- Rate limits return 429. A negative credit balance can return 402, even for free models.

**Gemini** ([rate limits](https://ai.google.dev/gemini-api/docs/rate-limits), [pricing](https://ai.google.dev/gemini-api/docs/pricing))

- Limits apply per project, not per key. The daily count resets at midnight Pacific time.
- The docs give no free-tier numbers for text models. See your own in [AI Studio](https://aistudio.google.com/rate-limit).
- The pricing page lists models with free usage, including `gemini-3.8-flash`.

**What this means for AEGIS**

- Load tests run on the simulated provider, because the free tiers are too small for them.
- Real-provider tests are capped at 20 calls per run, with one run per provider per day. That fits OpenRouter's 50 requests a day and Groq's 100.

## 2. Targets

Each comparison runs at least 3 times with fixed random seeds, and the lowest and highest results are reported.

### Target 1: live chat stays fast (agreed 2026-12-23)

**Target:** with batch and agent traffic running, live chat p95 latency (the time 95% of requests beat) is at most 2x its value when chat runs alone.

**Measured by:** timing each chat request from when it was scheduled to arrive to receiving the full answer. That includes waiting for a free connection, retries and any wait inside AEGIS, so slow periods are not hidden. The same traffic runs three ways: chat alone, everything without AEGIS, everything with AEGIS.

**Rules**

- All runs must pass, not just the average.
- Failed chat requests are counted and shown next to the p95.
- The provider's bad period is reported separately. The 2x target covers the rest of the run.
- The run without AEGIS must miss this target. If it does not, the scenario is too gentle: change the load, not the target.

### Target 2: live chat is not turned away (agreed 2026-12-23)

**Target:** 0 live chat requests rejected for lack of room.

**Measured by:** the load generator records how every chat request ended. Rejections are shown next to the total for each run.

**Rules**

- Every "no room" rejection counts: 429 (limit reached), 503 (queue full) and 504 (waited too long).
- The provider's bad period is reported separately.
- The run without AEGIS must reject some chat requests. If it does not, change the load, not the target.
- Live chat on its own must fit within the provider's limit.

### Target 3: abandoned requests are cancelled (agreed 2026-12-23)

**Target:** the provider call is cancelled within 1 second of the client leaving.

**Measured by:** some chat clients hang up partway through, at moments fixed by the seed. The load generator notes when each one left and the simulated provider notes when its work stopped, using the same clock.

**Rules**

- Every abandoned request must meet the target, not just 95% of them. The typical gap is reported too.
- A request still queued in AEGIS when its client leaves must never reach the provider.
- Claim freed capacity, not saved money. Some providers may bill a cancelled answer in full.

**Comparison:** cancellation on versus off inside AEGIS. Results must carry that label, and must not be presented as AEGIS versus no AEGIS: without AEGIS, the client's hang-up reaches the simulated provider directly. The "off" run must miss the target.

### Target 4: an agent stops at its budget (agreed 2026-12-23)

**Target**

- Call budget: 0 calls over.
- Token budget: at most 1 request over, meaning at most the tokens of the largest single request in that run.

**Measured by:** the simulated provider counts the calls and tokens it handled for each agent run, and that count is compared with the budget.

**Rules**

- Calls still in progress count against the budget. Each one reserves its input estimate plus `max_tokens`, corrected when the real usage arrives.
- When the agent sends no `max_tokens`, AEGIS applies a default and sends it to the provider, so the reserved amount is a real ceiling on the answer.
- The target must hold when the agent sends several calls at once. A dedicated test covers this.
- The agent in this test makes a different tool call each time, so loop detection does not stop it before the budget does.
- An agent that stays within its budget must never be stopped.
- The run without AEGIS must go past the budget.

**Limit:** a run is recognised by its `X-Aegis-Run-Id` header. An agent that does not send it has no run budget.

### Target 5: a looping agent is caught early (agreed 2026-12-23)

**Target:** after 5 identical tool calls in a row, 0 further requests from that run reach the provider. The number is a setting, with 5 as the default.

**Identical** means the same tool name and the same arguments. It does not mean identical messages.

**Measured by:** the load generator plays an agent that gets stuck, and the simulated provider counts the requests it receives after the fifth identical call.

**Rules**

- The conversation grows on every turn, as with real agents, so a check for identical messages could not pass this test.
- The same arguments with different spacing or order still count as identical.
- Healthy agents must not be stopped. Two are tested: one that repeats a call 4 times and then moves on, and one that uses the same tool with different arguments.
- The run without AEGIS must keep looping past the point where AEGIS would have stopped it.

**Limits**

- An agent alternating between two calls (A, B, A, B) is not caught. The run budget is the backstop.
- An agent that polls on purpose, such as checking whether a job is done, is stopped after 5 identical checks unless the setting is raised.

### Target 6: retries don't pile up (agreed 2026-12-23)

**Target:** at most 10% extra traffic from retries, where the percentage is repeats that reach the provider divided by original requests that reach the provider.

**Measured by:** every original request gets an ID that stays the same when it is retried. The simulated provider counts originals and repeats.

**Rules**

- Every repeat that reaches the provider counts, whether AEGIS or the app sent it.
- The apps retry in the same way in both runs: up to 2 retries for each request.
- The bad period's own percentage is shown next to the whole-run figure.
- The run without AEGIS must go over 10%.

**Also reported, without a target**

- Recovery time: how long chat takes to work again after the provider recovers.
- How many requests the circuit breaker refused.
- How many agent turns were begun again under a new request ID. After its retries fail, an agent waits and tries the same turn again as a new request. The provider sees an original, so this target does not count it as a repeat. The number is shown beside the percentage in every run.

This is a supporting feature, so its result is not a headline.

### Target 7: AEGIS itself adds little delay (agreed 2026-12-23)

**Target:** AEGIS adds under 5 ms at p95.

**Measured by:** light traffic with plenty of room under the limit, so nothing queues. For each request, take the client's total time and subtract the time the simulated provider measured itself spending on that request, not its configured delay. The same traffic also goes straight to the provider, and that figure is reported beside it. The result includes the trip across the laptop's local network.

**Rules**

- Deliberate waiting in the queue is not included. Target 1 covers its effect on chat.
- All of AEGIS's checks are on, including budgets, loop detection and logging.
- Agent conversations with a long history are measured separately.
- Results name the laptop and the conditions.

**Timer check (2026-12-23, on this laptop)**

- Go's normal clock is too coarse for this. The installed version, Go 1.27.5, reads a Windows clock that moves in steps. The Windows system clock moved in steps of about 2 ms here. That was measured from PowerShell, not from Go.
- Windows also has a high-resolution counter. Here it could tell apart moments about 0.007 ms apart, which is far finer than 5 ms needs.
- So the load generator and the simulated provider must both time this test with that counter (`QueryPerformanceCounter`), which Go can call without an added dependency.
- Before each run, the load generator checks its clock and refuses to report this target if the steps are larger than 0.1 ms.
- The Go team closed [a request for a finer Windows clock](https://github.com/golang/go/issues/67066) as completed on 2026-10-16, but the installed version still has the older code.

### Target 8: batch still makes progress (agreed 2026-12-23)

**Target**

- Batch gets at least 50% of the leftover room, meaning the provider's token limit minus the tokens chat and agents used. The limit counts the tokens refilled during the run plus those saved up at the start.
- At least one batch request finishes in every 15-second stretch.

**Measured by:** the simulated provider counts the tokens used by each kind of traffic and notes when each batch request finishes.

**Rules**

- The provider's bad period is reported separately.
- Batch always has work waiting, so a low figure means AEGIS held it back.
- The amount batch gets done without AEGIS is shown beside it. Batch will probably be slower with AEGIS, and the results must say so.

## 3. Test scenario

One run lasts 2 minutes. All traffic shares one simulated provider.

| Traffic | What it does | Connections |
|---|---|---|
| Live chat | About 2 requests a second at random moments. About 300 tokens in, 50 to 150 out. 10% of users leave early | up to 17 |
| Batch job | Workers that always have more work. About 800 tokens in, 400 out. 5% leave while waiting | 26 |
| Looping agent | Repeats the same tool call while its conversation grows | 1 |
| Over-budget agent | Makes different calls, 4 at once, with a budget of 30 calls | 4 |
| Two healthy agents | One repeats a call 4 times and moves on. One varies its arguments | 2 |

**The simulated provider**

- **Limit:** 120,000 tokens a minute, refilled continuously, with at most 10,000 saved up.
- **Bad period:** 80% of requests fail from 70 to 90 seconds. Results from 70 to 100 seconds are reported separately, which allows 10 seconds to recover.
- **Slows down when busy:** full speed for up to 7 answers at once, then slower for all of them. The 7 is frozen with the rest of the load.

**Runs, each with the same 3 seeds**

1. Chat alone.
2. All traffic without AEGIS.
3. All traffic with AEGIS.
4. All traffic with AEGIS and cancellation switched off.

That is 12 runs, about 24 minutes. The delay test (target 7) and a token-budget test with several calls at once (target 4) run separately.

**Rules**

- The load is tuned before AEGIS has any controls, until the run without AEGIS misses its targets. Then it is frozen.
- A run may send at most 5,000 requests. Every attempt counts, including rejected ones and retries. The load generator stops at the cap, and a run that reaches it is marked incomplete and not used as a result.
- Retries sent by AEGIS itself are counted by the simulated provider and reported.

**Frozen load (2026-12-23)**

The load is frozen in `scenarios/main.json`. Its SHA-256 hash, worked out with line endings written as LF, is:

```
86dd5ab91258a3bc852a7021aaef92c00506010020677509cc839628633f6715
```

The load generator refuses to start a baseline or comparison run with any other scenario. Changing the load means tuning again and repeating every baseline and comparison run.

- **Sending stops at 115 s.** All traffic is sent until then. At 120 s everything still running is cut off and reported as unfinished.
- **Chat counts if it is scheduled before 105 s.** Answers can take much longer than usual without AEGIS, so later requests would often be cut off by the end of the run. They are reported separately. This is the same in every run.
- **Two p95 values are shown for chat.** The p95 of answered requests decides target 1. The second one counts requests without an answer as the slowest, and says "no answer" if more than 5% got none. Clients who chose to leave are in neither.
- **Target 1 is compared seed by seed.** Each run with all traffic is compared with the chat-alone run of the same seed, and every seed must pass. This was written down before any baseline run.
- **After a final refusal or failed retries:** chat gives up. Batch moves on to its next item. An agent waits 2 s, then tries the same turn again as a new request. An agent told not to retry (`x-should-retry: false`) ends its run. The rules are the same with and without AEGIS.

| Agent | Tokens in at the start | Growth per turn | Pause between turns | Largest request |
|---|---|---|---|---|
| Looping | 300 | 46 | 1 s | 3,114 at its limit of 60 turns |
| Over budget | 300 | none | 1 s | 400 |
| Healthy, both | 300 | 46 | 3.15 s | 1,642 at turn 28, the most they reach at full speed |

"Largest request" is the input plus 100 tokens reserved for the answer.

**The healthy agents peak just under a known weak spot.** By hand, the design may miss the 15 s part of target 8 when agent requests grow above about 1,650 tokens. This load stays just below that, so passing here does not show that larger agent requests are safe. Those are tested separately, when the priority rules are built.

**Planned tokens a second at full speed** (seeds 1, 2, 3 and 101): chat 765 to 837, the two healthy agents together 475 to 476. Of the provider's 2,000, that leaves clear room for batch. Without AEGIS, the looping agent alone would use 789 to 839 at full speed, so a slow chat without AEGIS cannot be blamed on batch alone.

**Tuning history (2026-12-23)**

Tuning used 2 of the 6 allowed runs, both with seed 101. The load that was planned met every condition, so no load setting was changed. Both runs were valid, and the provider counted every attempt that was sent.

| | Run 1: chat alone | Run 2: all traffic, no AEGIS |
|---|---|---|
| Attempts | 290 | 3,155 |
| Chat p95, answered (requests) | 1.951 s (133) | 6.190 s (121) |
| Chat p95, counting requests without an answer | 1.951 s (133) | no answer (129) |
| Chat refused, counted part | 0 of 143 | 8 of 143 |
| Target 1: chat p95 against run 1 | - | 3.17x, missed |
| Target 2: chat turned away | - | 8, missed |
| Target 4: calls over the budget of 30 | - | 30, missed |
| Target 5: requests after 5 identical calls | - | 41, missed |
| Target 6: repeats divided by originals | 27.8% | 151.8%, missed |
| Agent turns begun again under a new ID | - | 27 |

Chat alone also goes over 10% repeats, all of them from the bad period. So part of the miss on target 6 comes from the provider failing and not from the other traffic. A 10-second trial with seed 100 ran before tuning, to check the tools. It is not a result.

**Limit on answers in progress**

- AEGIS has a setting that caps how many answers are in progress at once, with some places kept for chat.
- Results must report the value used, and say that it was chosen knowing how the simulated provider slows down. With a real provider, the user has to find a good value.

## 4. Assumptions

- **The simulated provider refills its limit continuously** instead of resetting it each minute. Real providers may differ, so results near the limit may not carry over to them.
- **The simulated provider charges tokens up front.** It takes input plus `max_tokens` when a request arrives and returns the unused part when the request ends. If a request has no `max_tokens`, it takes the input on arrival and the answer when it ends. Real providers may count differently.
- **What the simulated provider charges at the end.** A finished answer costs its real input and output. A cancelled one costs its input plus the answer tokens produced so far. A failed (500) or refused one costs nothing. An answer never goes past `max_tokens`. Without `max_tokens`, the stock can go below zero, and new requests get 429 until it recovers. Each 429 carries `Retry-After`.
- **The simulated provider slows down when it is busy.** Without this, rough estimates put chat at about 1.6x to 2.4x its normal p95 without AEGIS, too close to the 2x target to prove anything. Real providers may slow down differently or not at all.
- **How it slows down.** An answer is 0.5 s of work plus 1 s for every 100 tokens. With more than 7 in progress, each one runs at 7 divided by the number in progress, worked out again whenever one starts or ends. A failure takes the 0.5 s and holds a place while it runs.
- **Luck is repeatable.** Faults depend on the seed, the request ID and how many times the provider has accepted that ID. A 429 for lack of tokens does not change a request's luck. The bad period depends on the time, so a request that arrives at a different moment can still meet a different failure rate.
- **A run that hits the simulated provider's own safety cap** (64 requests in progress) is not valid and is not used. The cap protects the laptop and is not provider behavior.
- **The estimates behind this scenario are rough.** They came from a throwaway calculation, not from AEGIS. With full speed for up to 6 answers, a rough version of the controls gave 1.7x to 2.5x, so AEGIS may miss target 1. A value of 7 was not estimated.
