# AEGIS with real providers

Checked on 2026-12-28 with Groq, OpenRouter and Gemini. This was a small check of whether things fit together, not a load test and not a new comparison. The comparison with the simulated provider is in `results/COMPARISON.md`.

## 1. Result

**What went wrong**

- **2 of 45 calls through AEGIS got no answer.** AEGIS gave up after about 19 s and returned 502: one call to Groq, one to Gemini. The cause is not proven.
- **AEGIS's token estimate is too low for tool traffic on 2 of 3 providers** (real input was 1.46 to 1.73 times the estimate), and for long numbers on all three (3.79 to 3.83 times). So an ordinary agent that sends several calls at once can pass its token budget by more than target 4 allows.
- **Small answer limits can give an empty answer with status 200.** It happened when thinking used up the whole limit, and with every Gemini answer that had a limit of 4 tokens.

**What worked**

- AEGIS works with all three providers without a change to its code. Of 48 calls, 43 were answered, 3 got the error they were meant to get, and the 2 above failed.
- Tool calls, the answer limits that were tried and the token counts in the answers all worked through AEGIS.
- Groq charges and refills its token limit the way the simulated provider does, as far as this check could see.

**What this check cannot show:** how AEGIS behaves with a real provider under load. It sent one call at a time.

*All numbers in this section are measured.*

**Labels used below.** *Measured*: from the result files in `results/providers/`. *Simulated*: from the simulated provider. *Test*: AEGIS's code with made-up sizes. *Calculated*: worked out from the other numbers. *Docs* and *account page*: what the provider says, not checked by a call. *Guess*: nobody told us.

## 2. Conditions

| | Groq | OpenRouter | Gemini |
|---|---|---|---|
| Model | `qwen/qwen3.8-27b`; for the call with thinking `openai/gpt-oss-20b` | `nvidia/nemotron-3.5-super-vl:free`, host Nvidia | `gemini-3.5-flash-lite` |
| Calls sent | 18 | 18 | 12 (a shorter plan) |
| Answered / expected error / no answer | 16 / 1 / 1 | 17 / 1 / 0 | 10 / 1 / 1 |

- One run for each provider, on free tiers, from one laptop. One call at a time, with a pause of 21 s (Groq, OpenRouter) or 31 s (Gemini) after each.
- **One text of each kind.** So a number here is one example, not an average for a provider.
- 45 calls went through AEGIS and 3 directly to the provider, one for each.
- All text was made up. No call asked for more than 64 answer tokens.
- **The calls used the same AEGIS program as the published comparison.** Two fixes came afterwards (section 6). They were tested with local servers, not with real providers.
- **The limits typed in for Gemini (5 requests and 15,000 tokens a minute, 20 requests a day) were careful guesses,** not numbers from an account page. The result file says otherwise, because the checker always writes the same sentence there.

## 3. What works, and what was not tested

*Measured.*

| | Groq | OpenRouter | Gemini |
|---|---|---|---|
| Address | Works | Works | Works |
| `max_tokens` | Cut off at 16 of 16 | Cut off at 4 and 64 | Kept: no answer went over |
| `max_completion_tokens` | Cut off at 4 and 64 | Cut off at 16 of 16 | **Not tested** |
| The limit AEGIS adds to agent runs (64 here) | Accepted; the answer ended by itself at 39 | Accepted; ended by itself at 39 | Accepted; ended by itself at 38 |
| Tool call, and sending its result back | Works | Works | Works |
| Thinking tokens in the usage | Yes: 32 of 42 answer tokens | Yes: 64 of 64 | Not named. Input 31 and answer 0, but a total of 92 |
| Answer to a model that does not exist | 404, code `model_not_found` | 400, code `400` | 404, code `NOT_FOUND` |
| Limit headers | On every answer with status 200, not on the 404: tokens a minute and requests a day | None seen | None seen |

- **Gemini's 61 missing tokens** (92 - 31) are most likely thinking (guess). AEGIS counts the larger of the total and the sum, so it counted all 92.
- **Direct and through AEGIS, the same request has the same input count:** 489 (Groq), 494 (OpenRouter), 478 (Gemini).
- "None seen" means none among the headers that the checker saves. A header with an unknown name would not show.
- Whether Gemini sends its error as an object or as a list is not known. The checker reads both and does not save which.

**Not tested with any provider:** a 429, an error inside a 200, an added limit that really cuts an answer off, many calls at once, and long answers. None of the calls got a 429 or an error inside a 200.

## 4. How wrong the token estimate is

Before it sends a request, AEGIS estimates the input: 4 bytes count as one token. The table shows the real input divided by that estimate. 1 is exact. Above 1, the request used more than AEGIS thought.

*Measured. **Bold** is above about 1.37.*

| Text | Groq | OpenRouter | Gemini |
|---|---|---|---|
| Hindi | no answer | 0.61 | 0.42 |
| English | 0.84 | 0.85 | 0.82 |
| Chinese | 0.86 | 1.35 | 1.02 |
| Code | 1.16 | 1.13 | not sent |
| JSON | 1.22 | 1.34 | not sent |
| Short question | 1.17 | 1.34 | 0.79 |
| Short question, thinking on | **2.73** (another model) | 1.24 | 0.84 |
| Tool result | **1.46** | **1.58** | 0.87 |
| Tool definitions | **1.54** | **1.73** | 1.03 |
| Random letters and digits | **2.73** | **2.83** | **2.53** |
| Long numbers | **3.82** | **3.83** | **3.79** |

The error depends on the model as well as on the text: Chinese is 0.86 on one and 1.35 on another.

**Where 1.37 comes from** *(calculated)*: if an agent run has 4 calls open at once, each estimated at 1,000 tokens in and 100 out, it can pass its token budget by more than its largest request as soon as the real input is above about 1.37 times the estimate. With other sizes or fewer calls at once, the point is somewhere else.

**What this means for target 4.** The target allows an agent to pass its token budget by at most its largest request. Tool definitions and tool results were above 1.37 on two of the three providers. **So the token half of target 4 can be missed for ordinary agents that send several calls at once, not just for odd text.** The limit on the number of calls is not affected.

**What AEGIS does about it.** Once a run has answers, AEGIS compares their real input with its estimate and raises the next estimates of that run by the worst of the last 5.

| Case *(test, not a run)* | Real input 2 times the estimate | 4 times |
|---|---|---|
| Same kind of text all the time: raising helps | 0.48 of a request over | 0.73 over |
| The opening 4 calls use up the budget before any answer is in: too late | **1.90 over** | **2.93 over** |
| The text changes near the end of the budget: too late | **1.90 over** | **2.93 over** |

Raising works for the budget of a run. The limit for tokens a minute still uses the plain estimate, and is corrected after each answer.

## 5. The simulated provider against the real ones

**What matches Groq** *(measured)*

- **Input plus the full answer limit is charged up front.** Groq's counter fits this in 15 of 16 answers. In 8 of them the answer was shorter than its limit, so the difference is visible. In one answer it does not fit: 36 tokens were taken where 98 were expected. The reason is unknown.
- **The limit refills steadily.** All 16 reset times fit 8,000 tokens a minute.

**What this check does not show**

- Whether Groq gives back the tokens that an answer did not use. The simulated provider does. Groq's counter was full again before every next call, so nothing could be seen.
- How OpenRouter and Gemini limit tokens. Their saved headers say nothing about it.
- How a real provider slows down with many calls at once. The simulated one slows down for everyone above 7. This matters, because AEGIS's cap on calls at once was chosen knowing that number.
- How long longer answers take. The longest had 64 tokens.
- The delay that AEGIS itself adds. Real calls differ far more from one to the next than the delay measured in `results/COMPARISON.md`.

**Times.** The simulated provider needs 0.54 s for an answer of 4 tokens and 1.14 s for 64 tokens *(simulated: calculated from its settings, 0.5 s and then 100 tokens a second, with 7 calls or fewer at once)*. The same request sent to the real ones, every value in ms *(measured)*:

| | Simulated | Groq | OpenRouter | Gemini |
|---|---|---|---|---|
| Limit 4, through AEGIS | 540 | 799, 807, 313 | 1,227, 1,355, 711 | 840 (empty answer) |
| Limit 4, direct | 540 | 413 | 1,440 | 896 (empty answer) |
| Limit 64, through AEGIS | 1,140 | 382, 394 | 5,475, 1,748 | no answer |

All other calls with an answer, in ms, with the answer tokens in brackets *(measured, through AEGIS)*:

| Call | Groq | OpenRouter | Gemini |
|---|---|---|---|
| Long numbers | 734 (2) | 1,345 (2) | 906 (0) |
| Code | 198 (2) | 1,157 (2) | not sent |
| Hindi | no answer | 1,403 (2) | 3,027 (0) |
| JSON | 1,543 (2) | 628 (2) | not sent |
| Random letters and digits | 1,128 (2) | 732 (2) | 2,355 (0) |
| Chinese | 1,001 (2) | 763 (2) | 1,737 (0) |
| Tool definitions | 1,059 (26) | 721 (25) | 1,231 (17) |
| Tool result | 685 (30) | 967 (24) | 4,425 (24) |
| Other limit field | 252 (16) | 578 (16) | not sent |
| Agent | 869 (39) | 3,502 (39) | 1,664 (38) |
| Thinking on | 1,015 (42) | 1,893 (64) | 1,838 (61, all outside the answer) |

- **All real times include the network,** and sometimes the opening of a new connection. The simulated provider runs on the same laptop, so its times have practically no network in them. The two cannot be compared one to one.
- Waiting inside AEGIS is not in these times. It was 0 ms for every call.
- Groq also reports its own time, without the network: 79 to 536 ms for queue and work together. Between 66 and 1,390 ms of each call is left over for the network and everything else.
- **The simulated provider is far too regular.** The same request took 1,748 ms once and 5,475 ms another time on OpenRouter.

## 6. Problems found, and what was done

**No answer for 19 s.** Groq's call with Hindi text ended after 19,013 ms, Gemini's long answer after 19,048 ms *(measured)*. Both came after 22 to 31 s without traffic. That is 2 of the 42 calls that followed an earlier call through AEGIS.

- **The cause is not proven.** A kept-open connection that had died unnoticed is a guess. AEGIS did not log a reason then.
- AEGIS had no limit of its own for the wait on an open connection, apart from the limit for the whole call and the deadline. That is still so.
- **Done since:** AEGIS logs the kind of failure and whether the connection was an old one. The settings for real providers now close an unused connection after 10 s. This is expected to make the problem rarer, but it was not shown. With the default settings (30 s) it can still happen.

**Errors inside a 200.** OpenRouter's docs say that an error can arrive with status 200. None did in these runs. A test showed that AEGIS took such an answer for a success.

- **Done since:** AEGIS treats it like the same error sent with its own status. The app still gets the 200, so it has to look inside the answer.

**Empty answers.** *(measured)*

- OpenRouter with thinking on and a limit of 64: all 64 tokens went into thinking. The app got status 200 and no text.
- Gemini with thinking on and a limit of 64: the same, with 61 tokens outside the answer.
- Gemini with a limit of 4 and the lowest thinking level: 6 of 6 answers were empty and reported 0 tokens, also the direct one. The reason is not shown.
- **Nothing was changed. This is a warning:** do not use small answer limits with models that think. It also applies to the limit that AEGIS adds to agent runs without one: 1,024 tokens by default, 64 in the settings here. An app can notice the problem, because `finish_reason` is `length`.

## 7. Settings for each provider

**The limits, and where they come from**

| | Groq | OpenRouter | Gemini |
|---|---|---|---|
| Requests a minute | 10 (docs and account page) | 20 (docs) | 5 (**guess**) |
| Tokens a minute | 8,000 (docs and account page) | 15,000 (**guess**, the docs give none) | 15,000 (**guess**) |
| Requests a day | 100 (docs and account page) | 50 (docs, with less than 10 credits bought) | 20 (**guess**) |
| Tokens a day | 200,000 (docs and account page) | not listed | not listed |

Groq's answers also reported 8,000 tokens a minute and 100 requests a day *(measured)*. Gemini shows an account's limits at https://aistudio.google.com/rate-limit.

**What AEGIS uses** (`scenarios/aegis-real-groq.json`, `aegis-real-openrouter.json`, `aegis-real-gemini.json`). The figures below the settings are *calculated*, with AEGIS's margin of 5%.

| | Groq | OpenRouter | Gemini |
|---|---|---|---|
| `tokens_per_minute` / `token_stock` | 5,400 / 2,600 | 10,500 / 4,500 | 10,500 / 4,500 |
| `requests_per_minute` / `request_stock` | 8 / 3 | 16 / 4 | 4 / 2 |
| `added_limit_field` | `max_completion_tokens` | `max_tokens` | `max_tokens` |
| Full tank + one minute of refill, tokens | 2,470 + 5,130 = 7,600 of 8,000 | 4,275 + 9,975 = 14,250 of 15,000 | 4,275 + 9,975 = 14,250 of 15,000 |
| The same for requests | 2 + 7.6 = 9.6 of 10 | 3 + 15.2 = 18.2 of 20 | 1 + 3.8 = 4.8 of 5 |

All three also have 2 calls at once, no second tries by AEGIS, a pause of 60 s after a 429 without `Retry-After`, and unused connections closed after 10 s (30 s for Groq and OpenRouter and 45 s for Gemini when the calls were made).

**Why a full tank and one minute of refill must stay under the limit.** Think of a water tank that refills steadily. After a quiet time it is full. If many requests then arrive together, AEGIS empties the tank at once and also spends everything that flows in during the next minute. Both together are the most it can send in one minute. If that is more than the provider allows, the provider answers 429, although the average looks fine.

This holds for the estimate. Text that uses more tokens than estimated can still go over the limit.

**AEGIS knows no daily limit.** If the day's requests are used up, it pauses for at most 60 s after each 429 and then tries again. Watch the daily numbers yourself.

## 8. Known limits, and how to run the check yourself

**Known limits**

- After a 429, AEGIS reads the wait from the `Retry-After` header. A time in another header or in the body is not seen. OpenRouter's docs say that free models send none.
- `added_limit_field` is one setting for all models.
- The two calls without an answer were not repeated. So the estimate for Hindi on Groq and the time of a long answer on Gemini are missing.
- The new failure log, the shorter idle time and the handling of errors inside a 200 have not met a real provider yet.

**Run it yourself**

The checker sends at most 20 calls, one run a day for each provider, asks for at most 64 answer tokens and never repeats a call. It stops at a 429, 401, 402 or 403, or if an answer reports a cost. It saves token counts, times and a fixed list of headers. It never saves the key, the text of an answer or the message of an error.

Free tiers may use what you send: Gemini's price page says so for its free tier (docs). The checker sends made-up text.

1. Build AEGIS and the checker:

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/go.ps1 build -buildvcs=false -o bin/aegis.exe ./cmd/aegis
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/go.ps1 build -buildvcs=false -o bin/realcheck.exe ./cmd/realcheck
```

2. Look at every request before anything is sent. This needs no key and no network:

```powershell
.\bin\realcheck.exe -provider groq -dry-run -bodies
```

3. Put the key into an environment variable, and nowhere else: not in a file, not in a command. This asks for it without showing it. The last line removes it again.

```powershell
$env:GROQ_API_KEY = [Net.NetworkCredential]::new('', (Read-Host 'Key' -AsSecureString)).Password
.\bin\realcheck.exe -provider groq
Remove-Item Env:GROQ_API_KEY
```

For the others, use `openrouter` with `OPENROUTER_API_KEY`, or `gemini` with `GEMINI_API_KEY`. Gemini also needs your account's limits: `-rpm`, `-tpm` and `-rpd` (requests a minute, tokens a minute, requests a day).

The result is `results/providers/<date>-<provider>.json`. It also holds the hash of the AEGIS program and says whether it was the one of the published comparison. If a run stops early, a run on a later day sends the missing calls alone.

**This project already holds saved runs, and the checker counts them.** So it would now send 1 call to Groq, 1 to Gemini and none to OpenRouter. For a full check with your own account, use a copy of the project and move that provider's file out of `results/providers/` there. Keep to one run a day.
