# AEGIS: Design

AEGIS is a small traffic controller that sits between an AI application and its LLM provider. This design was written on 2026-12-23, before any code, and updated while AEGIS was built and measured. The targets it must meet are in [TARGETS.md](TARGETS.md).

Numbers marked *(start)* are starting values for settings. They get tuned later, and results report the values used.

## 1. The path of one request

```
 App
  |  POST /v1/chat/completions
  v
 1. READ      Read the whole request. Work out tenant, priority, run ID, deadline,
  |             token estimate, and whether this is a repeat (section 3.7).
  |             refuse: 400 not valid, 404 unsupported_path, 413 too_large,
  |                     413 exceeds_token_limit, 503 safety_limit
  v
 2. RUN GUARD Is this agent repeating itself, or over its budget?
  |             refuse: 429 loop_detected, 429 run_budget
  v
 3. BREAKER   Is the provider failing? Is this a repeat with no allowance left?
  |             refuse: 503 circuit_open, 503 retry_limit
  v
 4. QUEUE     Wait for a turn. Chat goes ahead of agents and batch.
  |             refuse: 503 queue_full, 504 deadline, 503 stopping
  |             client leaves: removed, never sent
  v
 5. START     One decision: a free place AND enough tokens AND a request to spare.
  |
  v
 6. CALL      Send to the provider. Client leaves: the call is cancelled.
  |             failed and worth another try: back to step 4, if allowed
  v
 7. SETTLE    Free the place. Swap the token estimate for the real usage.
  |             Tell the circuit breaker how it went.
  v
 App gets the provider's answer, or a reason why not.
```

Every step that decides something writes one log line with its reason. Prompts, answers and keys are never logged.

> **Go in plain words: goroutine.** A goroutine is a task that runs alongside others and costs very little. Go's web server starts one for each request, so a request waiting in the queue is a paused goroutine and does not hold up the rest.

> **Go in plain words: context.** A context is a "stop" signal passed along with a piece of work. Go's web server cancels a request's context when the client's connection closes. AEGIS hands that same context to the provider call, so when the client leaves, the call stops too.

## 2. Packages

A package is a folder of Go code with one job. The four that make decisions (`scheduler`, `budget`, `runguard`, `retry`) know nothing about HTTP and never read the clock themselves. They are given a clock, so tests can move time forward without waiting.

| Package | Job | Main types | Must not |
|---|---|---|---|
| `cmd/aegis` | Start the program, load settings, connect the parts, stop cleanly | none | Contain decision rules |
| `internal/proxy` | Read requests, call each part in order, forward to the provider, write answers | `Server`, `Request` (tenant, priority, run ID, deadline, estimate) | Decide who goes next, log prompts or keys |
| `internal/scheduler` | Queue, turn order and places in progress | `Scheduler`, `Ticket` (one waiting request), `Class` (`interactive`, `agent`, `batch`) | Know about HTTP, grow without limit |
| `internal/budget` | Requests and tokens per minute | `Budget`, `Settings` | Know about priorities or runs |
| `internal/runguard` | Per-run budgets and loop detection | `Guard`, `Reservation`, `Budget`, `Rule` | Keep the text of tool calls after checking them |
| `internal/jsonwalk` | Read a JSON body piece by piece without copying it | `Walker` | Refuse a body that the normal check accepts |
| `internal/retry` | Retry allowance, waiting time, circuit breaker, and memory of requests that were never sent | `Allowance`, `Breaker`, `Outcome`, `Unsent` | Send anything itself, or see a request body: it is given a hash |
| `internal/metrics` | Counters, the text at `/metrics` and the page at `/status` | `Registry`, `Record` (one finished request), `Pages` | Use tenant or run names as unlimited labels, or change anything in AEGIS |
| `internal/config` | Settings, defaults and checks at start-up | `Config` | Hold API keys |
| `internal/hiresclock` | A fine-grained clock for the test tools, comparable between programs | none | Be used for AEGIS's decisions |
| `cmd/mockprovider` | The simulated provider | `Provider`, `Scenario` | Share decision code with AEGIS, or a mistake could hide itself |
| `cmd/loadgen` | Send test traffic and write results | `Workload`, `Result` | Go past 5,000 attempts, 50 connections or 2 minutes |
| `cmd/compare` | Make the runs of the reports in `results/`, one at a time, and turn them into tables | `runner`, `runRecord` (one run) | Repeat a valid run, or go on with a program that has changed since the first run |
| `cmd/realcheck` | Send a few requests to a real provider and record the answers | `checker`, `provider` | Send more than 20 calls in a run, or save a key |
| `cmd/plaincap` | A plain cap on calls, for the test in `results/PLAINCAP.md` | `proxy`, `line` | Become a part of AEGIS |
| `cmd/demo` | Start the simulated provider and AEGIS and show the difference | `program`, `load` | Be used as a measurement |

AEGIS holds no provider key. It passes on the `Authorization` header it receives and does not store or log it.

**Headers.** AEGIS forwards all request headers except `X-Aegis-*` and the connection-level ones, such as `Connection`, `Keep-Alive`, `Transfer-Encoding` and `Upgrade`. One header is changed: if the app sends `Accept-Encoding`, AEGIS sends `Accept-Encoding: identity` instead, which asks for an answer that is not compressed. AEGIS has to read the token usage in it. If the app sends no such header, none is added.

AEGIS must never read `X-Mock-*` headers. The test tools use them, and AEGIS must not be able to tell a test from real traffic.

> **Go in plain words: mutex.** A mutex is a lock on shared data. A goroutine takes the lock, makes its change and releases it, so two requests cannot both take the last free place. AEGIS never waits for the network while holding one.

> **Go in plain words: interface.** An interface lists what something can do without saying how. The scheduler asks "are there enough tokens?" through an interface, so a test can hand it a simple stand-in.

## 3. Rules

### 3.1 Queue

- Each priority has its own waiting line with a fixed length *(start: interactive 50, agent 50, batch 100)*.
- A full line refuses at once with 503 `queue_full`, unless the push-out rule applies.
- **Push-out.** Without it, one tenant could fill a line and every other tenant would be refused. If the line is full and the arriving tenant has at least 2 fewer waiting requests than the tenant with the most, the newest request of that tenant is refused with `queue_full` and the new one takes its room.
  - With a difference of 1, two nearly equal tenants could keep pushing each other out.
  - It uses the same lock as handing out turns, so a request that has its turn is never pushed out. It was never sent, so trying again is safe.
  - The log says `pushed_out` and how long the request had waited.
  - Known limit: tenant names are trusted. A caller who invents many names gets around this rule and the turns between tenants.
- A request arrives when its body has been read and checked. That is what decides the order.
- **`Retry-After` for a full line** is the time a call has held its place lately, rounded up and kept between 1 and 60 s. About one full set of places comes free in that time, so the line should have moved. Before any call has ended it is 2 s.
- **A place** is given back when the provider call has ended, before the answer is written to the app, so a slow app does not hold up others.
- **Stopping AEGIS** answers every waiting request with 503 `stopping` and starts nothing new. A request that has its turn but has not been sent yet is not sent either. Running calls get 5 s to finish.
- **Safety stop.** AEGIS handles at most 280 requests at once *(start)*, in any state, and refuses more with 503 `safety_limit`. A call whose client has left still counts while it is running. It must be at least all the lines, the cap, the 20 requests that may be between their two tries (section 3.7) and 50 more, or AEGIS refuses to start. So a full line is always reported as `queue_full`.
- **Replies must be read within 10 s.** The time starts when AEGIS begins to write the reply, not when the request arrived. After that the connection is closed, so an app that never reads cannot keep its answer in memory.
- **Deadline.** Each request has one *(start: interactive 30 s, agent 120 s, batch 300 s)*, and the app can set its own. This is also the longest that a request can wait.
  - The clock starts when AEGIS begins to handle the request, so reading a slow body counts. It ends when the provider's answer is complete.
  - A deadline during the call ends the call, even with cancellation switched off. An answer that is already complete is still delivered.
  - If several things happen at the same moment, the order is: client left, AEGIS is stopping, deadline, turn.
  - A call that ran into its deadline never gives an early turn (section 3.2).
- A request whose deadline passes, or whose client leaves, is taken out of the line and never sent. This does not depend on the cancellation setting, which covers calls already sent.

**Example.** 100 batch requests are waiting. Number 101 gets 503 `queue_full` with `Retry-After`. A chat request arriving at the same moment joins its own line, which is empty.

> **Go in plain words: channel.** A channel is a pipe between goroutines. Each waiting request listens on its own channel, and the scheduler sends "your turn" down it. The request listens for "client left" and "deadline passed" at the same time and acts on whichever comes soonest.

**Memory, with the largest requests allowed** (1 MiB in, 2 MiB out). Calculated in advance, then measured with 20 requests in each state:

| State | Number | Calculated, each | Measured, each | Calculated in all | Measured, scaled up |
|---|---|---|---|---|---|
| Waiting | 180 | 1.25 MiB | 1.06 MiB | 225 MiB | 191 MiB |
| Between two tries, or waiting again for the second | 20 | 3.75 MiB | 3.06 MiB | 75 MiB | 61 MiB |
| Call, answer arriving | 7 | 5.75 MiB | 2.55 MiB | 40 MiB | 18 MiB |
| Being read | up to 73 | 1.25 MiB | 1.06 MiB | - | - |
| Being answered | up to 73 | 2.50 MiB | 2.00 MiB | 183 MiB | 146 MiB |
| **All lines full** | 280 | | | **523 MiB** | **416 MiB** |

- The measured figures are memory still in use after a clean-up. The calculated ones also allow for short-lived copies and more headers.
- **Between two tries** a request keeps its body and the provider's first answer, because the app gets that answer if there is no second try. AEGIS lets go of it when the second try has its turn. At most 20 requests are in this state.
- **All lines full is now 523 MiB calculated, slightly above the soft limit of 512 MiB,** and 416 MiB scaled up from the measurement. Before 2026-12-25 it was 423 and 336 MiB. It needs the largest bodies everywhere and failed answers of 2 MiB. Real error answers are small.
- **The extreme case is about 748 MiB calculated, 585 MiB scaled up from the measurement** (before: 670 and 524): 253 apps that all refuse to read a full-size answer within the same 10 s, and 20 requests between their tries. Both figures are above 512 MiB.
- **AEGIS sets itself a memory limit of 512 MiB,** unless `GOMEMLIMIT` is set. It is a soft limit: above it Go cleans up more often and gets slower, but does not stop. The extreme case can go over it.
- Not counted: open connections that are not sending a request, and requests with thousands of tiny headers.

### 3.2 Scheduling

Whenever a place frees up, tokens refill or a request arrives, the scheduler picks the next one:

1. **Overdue work.** If agents or batch have waited 5 s *(start)*, the class that has waited longest goes next. Its turn is held until it can start, so chat waits too. It may use the tokens kept for chat, or batch could wait too long (section 6).
2. **Chat.** Otherwise `interactive` goes ahead of everything else.
3. **Agents and batch.** They share what is left, with 2 agent starts for each batch start *(start)*. They must also leave 4,000 tokens *(start)* in stock for chat.

Within one priority, tenants take turns, so a tenant with 40 waiting requests and a tenant with 1 alternate. A tenant is remembered only while it has a request waiting.

**The exact rules**

- **When the 5 s start:** at the later of two moments, the class's last start or the arrival of its oldest waiting request. So a job that arrives after a quiet minute does not jump ahead of chat. A turn that was given but never used does not count as a start.
- **Early turn after an abandoned call.** A call whose client left has finished nothing, but its start has set back the 5 s clock. So the next agent or batch request of that class counts as overdue at once.
  - It begins when the call has ended and given its place back. With cancellation off, that is later than the client leaving.
  - It is for a request that is waiting then or arrives within the overdue time. After that it is dropped.
  - It comes once in a row. Another one is possible after a call of that class has ended without its client leaving.
  - It counts as an overdue turn, so the next rule still protects chat.
  - The provider must be all right. A 429, a 5xx, a timeout or a lost connection gives no early turn.
- **Overdue work must not starve chat.** While chat is waiting, a class gets one overdue turn, and then chat must start one request before that class gets another. Without this rule, slow calls free places less often than two classes become overdue, and agents and batch take nearly every place. In a test with one place and 6 s calls, chat started once in 10 minutes without the rule and 33 times with it. The cost for batch is waiting for at most one chat start.
- **The 2 to 1 share.** Agent starts since the last batch start are counted, but only while batch has a request waiting. After 2, the next turn belongs to batch. Any batch start sets the count back to 0. Overdue starts count too. If one class has nothing waiting, the other may go. No credit is saved up, and an agent line that empties between requests gains nothing.
- **Not enough tokens.** The request keeps its turn and nothing lower may start, so a small request cannot slip past again and again. Chat can still pass agents and batch that are not overdue.
- **After a provider 429 nothing starts** until the pause is over (section 3.4), not even overdue work.
- **A place and tokens are taken in one step.** A request never holds one while it waits for the other.
- **Waking up.** One alarm is set for the next moment that matters: there are enough tokens, a class becomes overdue, a pause ends or a deadline passes. The time is rounded up to a whole millisecond, so an alarm that rings a little early cannot cause a fast loop. A late alarm decides again from the current state.

The log says why each request went next: `turn` is `overdue`, `chat` or `share`.

> **Go in plain words: `time.AfterFunc`.** It runs a function after a set time, in a goroutine of its own. The scheduler uses one as its alarm clock, so nothing has to check again and again.

**Example.** The cap is 7 places. 4 are kept for chat in this example only (the default is 3), so agents and batch can use 3. In progress: 2 chat, 1 agent, 2 batch. Waiting: 1 chat (400 tokens), 1 agent (700), 1 batch (1,200). Stock: 6,000 tokens.

- The chat request starts. Stock is now 5,600.
- The agent request waits, because agents and batch already use their 3 places.
- A batch request finishes. It is the agents' turn, and 5,600 - 700 leaves 4,900, above the 4,000 kept for chat. The agent request starts.

### 3.3 Cap on answers in progress

- One setting caps the provider calls running at once *(start: 7)*. Another keeps some of those places for chat *(start: 3)*.
- **Why 3.** It was 4 until 2026-12-24. The value was chosen with one trial of each setting, both with seed 101, and a rule fixed before the runs: use 3 if its run is valid, chat p95 is at most 1.5 times that of chat alone (2.927 s), no chat is refused outside the bad period and batch gets a higher share than with 4. The result was a chat p95 of 2.258 s and a batch share of 70.2%, against 2.099 s and 50.4% with 4. Seed 101 is not used for the final comparison.
- The kept places must be fewer than the cap, or AEGIS refuses to start: agents and batch need at least one.
- Chat can use every place. Agents and batch together can use the places not kept for chat. Overdue work may take any free place.
- After a cancellation, AEGIS frees the place once it has closed the connection. The provider may notice a moment later, so it may briefly count 8 calls with a cap of 7.
- The starting values were chosen knowing that the simulated provider slows down above 7 answers at once. Results must say so. With a real provider, the user has to find a good value.

**Example.** 4 places are kept for chat in this example only (the default is 3). 3 batch requests are running and the other 4 places are empty. A fourth batch request waits, even though there is room. A chat user arriving now starts at once.

### 3.4 Budget: tokens and requests per minute

Think of a tank that refills steadily. Each request takes tokens out, and it waits if there are not enough.

- AEGIS sets its tank 5% below the provider's limit *(start)*, because its count is never exactly the provider's. That applies to the refill rate and to the size of the tank.

| Tank setting | Provider (simulated) | AEGIS *(start)* |
|---|---|---|
| Refill | 2,000 tokens a second | 1,900 a second |
| Maximum size | 10,000 | 9,500 |
| Stock at start-up | 10,000 (full) | 9,500 (full) |
| Kept for chat | - | 4,000 |

- The tank never holds more than its maximum. Tokens that are put back or refilled above it are lost.
- Starting full assumes the provider is full too. After a restart in the middle of traffic that may be wrong, and the provider may answer 429 until the counts agree. The starting stock is a setting.
- A real provider may not publish how much it lets you save up. The user then has to choose a tank size.
- AEGIS refuses to start if the tokens kept for chat are not less than the tank size.
- **Before sending,** it reserves an estimate: the size of `messages`, `tools`, `functions` and `response_format` in bytes, divided by 4, plus the most tokens the answer may use.
  - The answer limit is `max_tokens` or `max_completion_tokens`, the larger if both are set, times `n` (the number of answers).
  - `null` means not set. A limit or `n` that is not a whole number of at least 1 gets 400 `bad_request`.
  - Numbers above a billion are cut off there, so a huge limit times a huge `n` ends in 413 and never wraps around to a small number.
- **If the request sets no answer limit,** what happens depends on whether it belongs to an agent run:

| Request | Reserved for the answer | Sent to the provider |
|---|---|---|
| In an agent run | 1,024 *(start)* | `max_tokens: 1024` is added, so it is a real ceiling |
| Not in an agent run | 1,024 *(start)* | Unchanged, so the answer can be longer than the estimate |

- **After the answer,** it swaps the estimate for the usage the provider reported, and puts back the difference.
- **Usage** is the larger of the reported total and the sum of input and answer. If it is missing, zero, negative or not a number, the reservation is kept.
- **Requests per minute** are a second tank with the same margin. It is off by default *(start: 0)*. A `tokens_per_minute` of 0 switches the token tank off, with a warning at start-up.
- **If the provider still answers 429,** AEGIS starts nothing new until the provider's `Retry-After` has passed.
  - It is read as seconds or as a date. A date is compared with the provider's own `Date` header if there is one.
  - If it is missing, not readable, 0 or in the past, the pause is 1 s *(start)*. It is never longer than 60 s *(start)*.
  - A second 429 can make the pause longer, but not shorter.

| How the call ended | Tokens | Request |
|---|---|---|
| Never sent, including a crash before sending | All returned | Returned |
| Answered, with usage | Replaced by the real usage | Counts |
| Refused by the provider: 429, 5xx or any other error such as 400, also inside a 200 (section 3.7) | All returned | Counts |
| An error inside a 200 without a usable code | Kept in full, because nobody knows what the provider did | Counts |
| Cancelled, timed out, deadline passed, connection dropped, answer too large, answer without usage, compressed answer, or a crash after sending | Kept in full, because the provider may have done the work | Counts |

Each reservation is settled once, together with giving back the place. Trying it a second time changes nothing.

**How far the tank can go down.** Real usage can be above the estimate, so the stock can drop below zero. Two limits stop one absurd usage figure from blocking AEGIS for hours. A figure that was cut is logged as a warning.

- **Lowest level:** 20 s of refill *(start)*, which is -38,000 tokens. It is never less deep than one full tank.
- **One call** can add at most one full tank of debt *(start)*, 9,500 tokens. So one absurd figure costs about 5 s.
- **Why 20 s.** Nothing starts while the tank is below zero, not even chat, and chat's deadline is 30 s. AEGIS warns at start-up if refilling from the lowest level takes as long as the interactive deadline or longer.
- **Before 2026-12-24 the lowest level was one full tank (-9,500), which hid debt.** The table shows the most tokens in one minute, with 7 calls always busy and real sizes up to 10,000 tokens. The provider allows at most 130,000 (120,000 and 10,000 saved up). The figures come from the real budget code with a hand-moved clock. The pause after a provider 429 is left out, so they are the worst case.

| Real use, times the estimate | -9,500 (before) | 20 s (chosen) | 30 s |
|---|---|---|---|
| 1 | 123,300 | 123,300 | 123,300 |
| 1.33 | 132,202 | 132,202 | 132,202 |
| 2 | 147,000 | 147,000 | 147,000 |
| 4 | 230,400 | 160,000 | 160,000 |

- **AEGIS still goes over the provider's limit at 1.33, 2 and 4 times,** because the calls are already running when it learns the real figure. The pause after a provider 429 is the backstop.
- **A request without an answer limit is reserved at 1,024 but may really use more.** It is the most likely cause of such a debt.

> **Go in plain words: the way of a reservation.** The proxy works out the estimate on arrival and hands it to the scheduler with the request. The scheduler takes a place and the tokens in one step, under its lock. When the call ends, the proxy says how it ended, and the scheduler gives back the place and corrects the tank in one step too. `defer` makes sure of this: it runs a function when the surrounding one ends, whatever the reason, even a crash.

> **Go in plain words: context deadline.** A context is the stop signal handed to a call. One with a deadline fires by itself at that time, and the connection to the provider is closed.

**Example.** The provider allows 120,000 tokens a minute, so AEGIS uses 114,000, or 1,900 a second. A batch request has 3,200 bytes of messages and allows 400 answer tokens. AEGIS reserves 3,200 / 4 + 400 = 1,200. The provider reports 790 in and 250 out, 1,040 in total, so 160 go back.

**Example, no answer limit.** A chat request has 1,200 bytes of messages and sets no limit. It is not in a run, so AEGIS reserves 1,200 / 4 + 1,024 = 1,324 and leaves the request as it is.

- The answer is 100 tokens. The real usage is 400, so 924 go back.
- The answer is 3,000 tokens. The real usage is 3,300, so AEGIS takes 1,976 more. The tank may drop below zero, and new requests then wait for it to refill, about 1 s here. The running answer is never cut off.

**Requests that could never fit.** A reservation larger than the tank would wait until its deadline for nothing. AEGIS checks this on arrival and refuses at once with 413 `exceeds_token_limit`:

| Priority | Largest reservation allowed |
|---|---|
| `interactive` | The whole tank: 9,500 |
| `agent`, `batch` | The tank minus the tokens kept for chat: 9,500 - 4,000 = 5,500 |

- The refusal is final, so it carries `x-should-retry: false`. The message gives the size of the reservation and the limit, and suggests a shorter input or a lower `max_tokens`.
- The check uses the estimate, so a large `max_tokens` is refused even if the real answer would have been short.
- Overdue work may use the tokens kept for chat, but the 5,500 limit still applies. Otherwise a request could fit or not depending on how long it had waited.
- The refused request uses no run budget and never joins the queue.

**Example.** A batch request has 8,000 bytes of messages and `max_tokens` of 4,000. It needs 8,000 / 4 + 4,000 = 6,000, more than 5,500, so it is refused at once. With `max_tokens` of 3,000 it needs 5,000 and joins the queue. The same 6,000 request sent as `interactive` is accepted.

### 3.5 Run guard: budgets for one agent run

A run is recognised by its tenant and `X-Aegis-Run-Id` together. Each run has a budget for calls, tokens and time *(start: 100 calls, 200,000 tokens, 30 minutes)*.

- **Budgets for some runs.** `run_rules` in the settings give a tenant's runs, or only those whose ID starts with a given text, their own budget. The order is: longest matching rule, then the tenant's rule, then `run_budget`. A number that a rule leaves out comes from the next one in that order.
- The check happens on arrival, before the queue. Checking and reserving are one step, so several calls sent at once cannot share the same last place.
- Calls still waiting or in progress count in full: one call each, and the reserved tokens.
- Every attempt that reaches the provider counts as a call, including retries. A retry that would go over the budget is not sent.
- **Time.** The clock starts when the first call of the run is accepted, so waiting counts. When time is up, new calls are refused. Calls that were accepted may finish, so a run can go over its time by one deadline.
- **Forgetting.** A run is forgotten after 30 minutes *(start)* without a call, but never while one is waiting or in progress. Every call with the run's ID counts, also a refused one, so a run that keeps calling cannot get a fresh budget.
- **Number of runs.** AEGIS tracks at most 10,000 runs *(start)*, then refuses new ones with 503 `too_many_runs`. `Retry-After` is the time until the next idle run is forgotten, at most 60 s. With the longest names allowed, 10,000 runs took 5.5 MiB in a test.

**Adding an answer limit.** If a request in a run sets neither `max_tokens` nor `max_completion_tokens`, AEGIS adds 1,024 *(start)*, and the reply carries `X-Aegis-Added-Max-Tokens: 1024`.

- The two limits are matched by their exact names. `Max_Tokens` does not count as a limit, because a provider may ignore it, so AEGIS adds one.
- Every other byte of the body stays as it was. A limit that is `null` is filled in, so no field is there twice.
- The limit is for each answer, so with `n` answers AEGIS reserves `n` times as much.
- Some models accept only `max_completion_tokens`. The setting `added_limit_field` chooses which one is added.

**How a call is settled**

| How it ended | Call | Tokens |
|---|---|---|
| Never sent: line full, deadline or client left in line, stopping, a crash before sending | Returned | Returned |
| Refused by the provider: 429, 5xx or any other error | Counts | Returned |
| Answered, with usage | Counts | Replaced by the real usage |
| Sent, but cancelled, timed out, dropped, without usage, or a crash after sending | Counts | Kept in full |

Each reservation is settled once, before the agent gets its reply. Before AEGIS sends a second try (section 3.7), it settles the first one and asks the guard for one more call in the same way. If that is refused, the app gets the provider's failed answer.

**Final or temporary**

- `run_budget` is final. It is used only if nothing can change it: time is up, the calls already sent reach the budget, or the tokens really used leave no room for this request.
- `run_budget_reserved` is temporary. The rest of the budget is held by calls that are still waiting (for calls) or have not ended (for tokens). `Retry-After` is the same figure as for a full line (section 3.1).

**Raised estimates.** An input estimate can be far too low. So the guard compares the input that the provider counted with the estimate, for the last 5 answers of the run, and raises the input part of new and open calls by the worst of them.

- It never goes below the plain estimate. The answer part is not raised, because it has a real ceiling.
- Inputs under 256 tokens count as 256 in the comparison, because every request has a few tokens of its own.
- An answer without a valid input count (`prompt_tokens`) teaches nothing.
- **If only the raised estimate does not fit and the run has no other call open, the call goes ahead.** Otherwise one odd answer could block a run for good, because without new answers the estimate would never come down. The cost: such a call can take the run over its budget by less than its own size. In the test it was up to 0.73 of the largest request, with real input at 4 times the estimate (section 8).
- **If other calls are open, that refusal is `run_budget_reserved` and never `run_budget`.** A final refusal would end a healthy agent for good. `run_budget` for tokens depends on the plain estimate alone.
- **It is for the run budget alone.** The 413 check and the token tank keep the plain estimate.

**Example, calls.** The budget is 30 and 27 are used. The agent sends 4 at once. Three are accepted and the fourth gets 429 `run_budget_reserved`, because one of the three may still leave the line without being sent. If one does, its place is free again. Once all three have been sent, the refusal is final: `run_budget`.

**Example, tokens.** The budget is 20,000. 17,000 are used and two calls in progress hold 1,200 each, which makes 19,400. A new call needs 1,200, which would make 20,600, so it is refused. This refusal is temporary, because the two calls may use less than they hold. The reason is `run_budget_reserved`, with `Retry-After`. If the 17,000 used were 19,000, the refusal would be final: `run_budget`.

**Limits**

- Tokens can go over if the input estimate is too low. Section 8 has the measured cases that still miss target 4.
- A run is refused when its next call *might* not fit, even if the real answer would have been short. Budgets need room for one full-size answer.

### 3.6 Loop detection

AEGIS looks for repeated **tool calls**. It does not compare messages, because an agent's messages grow on every turn. The agent sends its whole conversation each time, so the evidence is already in the request:

1. Walk through the conversation and list the tool calls the model made, in order.
2. Rewrite the arguments of the last few calls in one standard form: keys sorted, extra spaces removed. Numbers are never converted, because large ones would be rounded. Arguments that are not valid JSON, have duplicate names or are longer than 64 KiB are compared as they are.
3. Count how many calls at the end of the list have the same tool name and the same arguments.
4. If the count reaches the setting (5 by default), refuse with 429 `loop_detected`.

A new message from the user resets the count, because a person has stepped in. This is a setting, on by default. Agents that write their own "continue" messages as the user would escape the check, so they should turn it off.

**Example.** The conversation ends with these calls:

| Call | Tool | Arguments | Count |
|---|---|---|---|
| 1 | `grep` | `{"path":"src","pattern":"TODO"}` | 1 |
| 2 | `read` | `{"path":"main.go"}` | 1 |
| 3 | `grep` | `{"path":"src","pattern":"TODO"}` | 1 |
| 4 | `grep` | `{"pattern":"TODO", "path":"src"}` | 2, same call in a different order |
| 5 to 7 | `grep` | same again | 5 |

The request carrying call 7 is refused. If the agent sends it again it is refused again, because the conversation still ends the same way.

- **Several calls in one message** count one by one, in order. The older `function_call` counts as one call, unless the message also has `tool_calls`. Call IDs are ignored.
- **Only the role `user` resets the count.** `system`, `developer`, `tool` and assistant text do not.
- **The check never refuses a request because it cannot read it.** It accepts duplicate names and invalid UTF-8, as the body check does. If it still cannot read a body, the request goes on and the log says `body_not_understood`.
- **Memory:** it reads the body piece by piece and keeps nothing afterwards. A body of 1 MiB took less than 0.01 MiB more in a test.

This works without a run ID. It does not catch an agent that alternates between two calls, or one that deletes its older messages. The run budget is the backstop for those.

### 3.7 Retries and circuit breaker

**Which failures are tried again:** 429, 500, 502, 503, 504, and connections that fail before the whole answer has arrived. AEGIS tries at most once more, and never if the app already marks the request as a retry.

**An error inside a 200.** Some providers send an error with status 200. AEGIS treats it like the same error sent with its own status. This applies only if the status is 200 and the answer has `error` and no `choices`; `null` counts as not there. An error inside a choice, or in a list, is handled like any other 200.

| Code inside | Tokens | Second try | Breaker | Pause for new starts |
|---|---|---|---|---|
| 429 | Returned | Possible | Neither | Yes, as after any 429 |
| 500, 502, 503, 504 | Returned | Possible | Failure | No |
| Any other from 400 to 599 | Returned | No | As that status: a failure from 500 on | No |
| Missing, a text such as `"429"`, or any other number | **Kept** | No | Failure | No |

- The app gets the provider's answer unchanged, with its 200, after any second try.
- The log shows `error_in_200` and `error_code_in_200` (0 if there is no usable one), and `first_error_code_in_200` if a second try followed. Never the text of the error.

**Failed connections in the log.** If a connection fails, `connection_failure` gives the kind: `timeout`, `reset`, `aborted` (this computer gave the connection up), `refused`, `name_lookup`, `certificate`, `closed_early` or `other`. Go's own error text is never logged, because it can hold an address.

- `connection_reused` and `connection_idle_ms` show whether the connection had served an earlier call and how long it had been unused since. `first_connection_failure` is the kind for the first try, if a second one followed.
- A client that left, the app's deadline and AEGIS's own `provider_timeout` end a call on purpose. They keep their reasons, and `connection_failure` stays empty.

> **Go in plain words: httptrace.** It is a hook: a function that AEGIS hands to Go's HTTP code, which calls it when it has a connection for the request. Go may do that from another goroutine, even after the request has ended. So a lock guards the noted values, and the request takes a copy.

**How long it waits:** the provider's `Retry-After` if there is one. Otherwise a random time up to 0.5 s, so requests that failed together do not return together.

**The journey of one failed call**

1. The provider answers with an error. The place, the tokens and the run budget are settled at once, and the breaker is told.
2. AEGIS takes 1 from the allowance and waits, outside the lines. The first answer is kept.
3. It asks the run guard for one more call and joins the back of its line.
4. When its turn comes, the first answer is dropped and the call is sent. The app gets the result of the second try.

The deadline is the same for both tries.

| What can stop the second try | The app gets |
|---|---|
| No allowance, the wait would pass the deadline, the breaker is open, the line is full, the run budget is used up, or 20 others are between their tries | The first answer, or 502 if there was none |
| The deadline passes in the line | 504 `deadline` |
| AEGIS is stopping | 503 `stopping` |
| The client leaves | Nothing |

In every case the allowance, the run guard's call and the tokens come back exactly once. The log gives the reason as `second_try`.

**The allowance:** each original request sent to the provider adds 0.1, and each repeat costs 1, paid before it joins the line. It starts at 0 and holds at most 20 *(start)*. Agents and batch must leave 10 of them for chat *(start)*. So repeats that AEGIS can see stay at or below 10% of originals. It counts in whole hundredths, so no rounding can add up.

**Retries sent by apps** count too. AEGIS recognises one by a single sign: the `x-stainless-retry-count` header, which the OpenAI SDK adds.

| Header | AEGIS treats it as | Effect |
|---|---|---|
| 1 or more, and an earlier try was sent to the provider | A repeat | Costs 1 from the allowance. With none left: 503 `retry_limit`, final for chat and batch |
| 1 or more, but no try was ever sent | An original | Same as an original |
| 0 | An original | Adds 0.1 to the allowance once sent |
| Missing or not a number | An original, because AEGIS cannot tell | Same as an original |

**For agents, `retry_limit` is temporary:** it comes with `Retry-After: 5` and without `x-should-retry: false`. The 5 s are a setting, `agent_retry_after`, and were not tuned; 0 makes it final. An agent that is told not to try again loses its whole run over one call, and the allowance fills up again. Being refused does not make the repeat free: when the agent comes back, it still costs 1.

AEGIS does not guess that an unmarked request is a retry by comparing it with others, because two users can honestly ask the same thing.

**When it cannot tell,** an unmarked retry is let through like any other request and even adds 0.1 to the allowance. The 10% limit does not hold for such apps. They are still held back by the open breaker (if it is switched on), the queue, the token budget and, for agents, the run budget. The metrics count requests without the header, so the gap is visible.

**Retries of requests that were never sent.** If AEGIS refused a request, or its client left the queue, the provider never saw it. Its retry is not a repeat, so it costs nothing and cannot get `retry_limit`. AEGIS recognises these with a small, short-lived memory:

1. When a valid request ends without any try of it being sent, AEGIS makes a hash of the tenant and the body, and adds 1 to a count stored under that hash. The body counts as the app sent it, without the `max_tokens` that AEGIS may have added.
2. When a marked retry arrives, AEGIS looks up its hash. If the count is above 0, it takes 1 off and treats the retry as an original.
3. If that retry is refused too, it is remembered again, so the next one is also free.
4. A repeat of a request that *was* sent is never put in this memory, even when AEGIS refuses it. It stays a repeat.

> **In plain words: hash.** A hash is a fixed-size fingerprint of some data. The same data always gives the same fingerprint, and the data cannot be read back out of it. AEGIS mixes in a random secret made at start-up, so nobody could test guessed prompts against the fingerprints. They are never logged or written to disk.

| Limit on this memory | Value *(start)* |
|---|---|
| Kept for | 2 minutes, the longest `Retry-After` the OpenAI SDK's code sets as its limit. AEGIS itself never asks for more than 60 s |
| Entries | 10,000. The oldest is dropped when it is full |
| Size | 32 bytes of hash, a count and a time per entry: 1.8 MiB in all when full (measured) |
| Time for one hash | 1.2 to 1.3 ms for a body of 1 MiB (measured). Made for requests that were never sent, and for marked retries while the memory is not empty |

The count matters when two users of one tenant send the same text. If one was sent and the other refused, one retry is free and one costs 1, whichever comes back sooner. The total is right.

**When the memory misses.** The retry is treated as a repeat and costs 1. This happens if the entry was dropped or expired, AEGIS restarted, or the app changed the body between tries. The OpenAI SDK builds each retry from the same request, so its body should match. The opposite mistake is possible too: if a refused request is never retried, its entry could make one identical repeat free within 2 minutes.

**What counts as sent:** any attempt to call the provider, including one that fails to connect, because AEGIS cannot always tell whether the provider saw it.

A repeat that is allowed but then never sent, for example because the queue is full, gets its 1 back.

**Example,** with the breaker switched on. The allowance is 0. Chat request A arrives while the breaker is open and gets `circuit_open`. Its retry comes 3 s later with count 1. The hash is found, so it passes as an original and adds 0.1 once sent. Request B was sent and the provider answered 500. Its retry is not in the memory, so it needs 1 from the allowance, and gets `retry_limit`.

**Why the breaker is off by default.** Four variants were compared in the simulation: the real AEGIS code and the frozen load, with a played provider and fake time. **These are simulation results, not real runs.** Seeds 1 to 3 were not used.

| Variant | Second try and limit on repeats | Breaker | `retry_limit` for agents |
|---|---|---|---|
| Before these features | Off | Off | Never sent |
| A | On | On | Final |
| B | On | On, with 0 to 3 s of chance added to `Retry-After` | Final |
| C | On | Off | Final |
| **D, the default** | On | Off | Temporary, 5 s |

1. **First rule, seeds 100 to 159, fixed before the numbers for A, B and C.** The best variant has the fewest seeds that miss any of targets 1, 2, 6 and 8. The breaker stays on if A or B is within 2 seeds of C. Otherwise stop. The result was A 14, B 26 and C 0 of 60, so it stopped.
2. **That rule did not count healthy agents.** C told at least one of them to stop in all 60 runs, because a final `retry_limit` ends an agent's run. So C was not taken, and D was made.
3. **Second rule, fixed before the numbers for D.** At most 2 of 60 seeds miss any of the four targets, a healthy agent is told to stop in at most 2 of 60 runs, and healthy agents finish at least as many turns as in A (middle values). D met it with seeds 100 to 159, and again with the new seeds 200 to 259.

Each cell shows seeds 100 to 159, then 200 to 259. Ranges are lowest / middle / highest.

| | Before | A | D |
|---|---|---|---|
| Seeds that miss target 1 | 0, 0 | 7, 4 | 0, 0 |
| Target 2 | 0, 0 | 8, 9 | 0, 0 |
| Target 6 | 60, 60 | 0, 0 | 0, 0 |
| Target 8 | 0, 0 | 0, 0 | 0, 0 |
| Any of the four | 60, 60 | 14, 13 | **0, 0** |
| Runs in which a healthy agent was told to stop | 0, 0 | 2, 1 | **0, 0** |
| Healthy agents' turns finished, of 56 | 29 / 34 / 41, 29 / 34 / 39 | 24 / 28.5 / 34, 22 / 29 / 32 | 27 / 32 / 37, 26 / 32 / 36 |
| Chat p95 against chat alone | 1.10 / 1.24 / 1.46, 1.12 / 1.27 / 1.55 | 1.13 / 1.30 / 3.61, 1.13 / 1.34 / 2.93 | 1.10 / 1.23 / 1.46, 1.12 / 1.26 / 1.55 |
| Chat answered, 70 to 100 s | 23 / 38 / 55, 22 / 37.5 / 50 | 20 / 29.5 / 57, 15 / 30 / 49 | 20 / 29.5 / 42, 16 / 29 / 39 |
| Calls while the provider is failing | 116 / 150.5 / 200, 107 / 149.5 / 175 | 18 / 21 / 39, 18 / 21 / 38 | 105 / 126 / 162, 94 / 125 / 151 |
| Repeats divided by originals, % | 17.5 / 25.1 / 33.0, 15.9 / 25.0 / 29.9 | 0.6 / 2.2 / 4.1, 0.6 / 2.1 / 4.0 | 6.6 / 7.0 / 7.4, 6.6 / 7.0 / 7.5 |
| The same with agent turns begun again counted as repeats, % | 18.0 / 25.9 / 34.0, 16.5 / 26.0 / 31.3 | 0.6 / 2.7 / 4.7, 0.9 / 2.4 / 4.5 | 7.4 / 8.2 / 8.9, 7.3 / 8.0 / 8.8 |

- **The cost: with the breaker off, AEGIS sends about 6 times as many calls to a failing provider** (126 against 21, middle values).
- **Why A misses targets.** Refused chat keeps its connections while it waits for its `Retry-After`. New chat then waits for a connection and in line after the bad period (target 1). Chat due just before the bad period meets the open breaker on its retry (target 2). Without the breaker most of those requests fail with the provider's 500, which target 2 does not count.
- **Not tested:** a provider that hangs instead of failing quickly, a provider that gets worse from extra calls, and apps that free their connection while they wait for their next try. In those cases the breaker may be worth switching on.

**The circuit breaker** is off by default. When it is switched on, it has three states:

- **Closed (normal).** It remembers the last 20 results for 60 s. With at least 10 results and half or more failed, it opens.
- **Open.** Lasts 3 s *(start)*. Nothing is sent. Requests already in line stay until their deadline.
- **Testing.** One request at a time is sent: chat, then agents, then batch. Two successes in a row close it and clear its memory. One failure opens it again.

**New requests while it is not closed** get 503 `circuit_open`, with one exception: a request may wait to be the next test if nobody of its own or a higher priority is waiting. Without this a batch request that is already in line would do the testing, and its answer takes much longer. `Retry-After` is the rest of the open time plus 3 s for the tests *(start)*, so 3 to 6 s. The setting `retry_after_spread` can add a random number of whole seconds. It is off: in the simulation 0 to 3 s more made target 1 worse (21 seeds of 60 missed it instead of 7), because refused chat held its connections longer.

**Results from before do not count.** Every change of state begins a new period, and each call belongs to the period it started in. A late result gives back its place and tokens, and says nothing to the breaker.

**A test that hangs** loses its role after 10 s *(start)* and the next request takes over. Its call goes on, and its result still counts.

**When the breaker opens,** a held overdue turn and early turns are dropped, so that they cannot block the chat test. **When it closes,** the 5 s clocks of agents and batch start again. Otherwise both would be overdue and go ahead of chat.

**A pause after a 429** works beside the breaker: both must allow a start. A 429 counts as neither success nor failure.

With one provider there is nowhere else to go, so an open breaker always refuses. It is never bypassed.

**Three switches** turn off the second try, the limit on repeats and the breaker. With all three off, 60 simulated runs gave exactly the results of the code before.

**Example,** with the breaker switched on. 200 originals have been sent, which earned 20 repeats, and 6 are used. The provider starts failing 80% of calls. After about 13 more results, half of the last 20 have failed and the breaker opens. New requests are refused for 3 s, then one chat request tests the provider. It fails, so the breaker opens for 3 s more. Once the provider recovers, two tests succeed and traffic returns.

### 3.8 Metrics and the status page

Built on 2026-12-28. `results/METRICS.md` has the measured cost.

- **Three addresses on the same port, for reading only:** `/metrics` (Prometheus text format), `/status` (a page for people) and `/status/data` (the numbers for that page). The page needs no internet, refreshes every 3 s and stops while its tab is hidden.
- **One source.** When a request has ended, AEGIS makes one record. The log line and the counters both come from that record, so they cannot disagree. Each request is counted once, however it ended.
- **Counting never harms a request.** It happens after the answer and the log line. If it crashes, the crash is caught and logged once, and `aegis_not_counted_total` says how many requests are missing.
- **The number of rows is limited.** Every label comes from a fixed list. Tenants named under `tenants` or `run_rules` in the settings get their own rows, at most 50 of them. All others are `(other)`, and requests without a name are `(no name)`. That makes 415 to 615 rows. AEGIS warns at start-up if more than 50 are named.
- **Never shown:** prompts, answers, keys, run IDs and error texts. Run IDs stay in the log.
- **Last minute.** Seven slots of 10 s are used again in turn, so the memory does not grow. The page says that it covers the last 60 to 70 s.
- **Percentiles are estimates.** AEGIS counts how many requests fall between two of 21 fixed steps, from 0.01 to 300 s. The page marks them with "about".
- **Reading does not hold up requests.** The counters have a lock of their own. The scheduler's lock is held only to copy a few numbers, however many requests are waiting. Looking starts no request and changes neither the tokens nor the breaker.
- **Limits for readers:** 4 at once, then 503. A reader that takes nothing loses its connection after 2 s. Readers do not count as app traffic or towards the 280 requests of section 3.1.
- **Other websites are kept out.** The name in the address must be `127.0.0.1` or `localhost`, otherwise 403. That stops a website that points its own name to this computer. No answer carries a header that lets other sites read it, and the page cannot be shown inside another one.
- **Two fields in the log since then:** `provider_ms` and `first_provider_ms`, the time of the last and of the earlier provider call.

> **Go in plain words: lock or atomic counters?** An atomic counter is one number that many goroutines can raise safely without a lock. One request changes several numbers here, and a reader should see all of them or none. So the counters share one mutex, which is held for a very short time.

## 4. What the caller receives

Refusals are JSON with a machine-readable `reason`. Final refusals also carry `x-should-retry: false`, which tells the OpenAI SDK not to try again.

- **Labels that are not valid** are refused with 400 `bad_request`: a misspelled priority, a deadline that is not a whole number of milliseconds up to one hour, a tenant name with characters other than letters, digits, dots, dashes and underscores, or a run ID with spaces. Treating a misspelled `batch` as live chat would hide the mistake.
- **AEGIS reads the provider's whole answer before passing any of it on,** up to 2 MiB *(start)*. That is how it can still say 502 when the connection drops halfway.

| What happened | Caller receives | Worth retrying? | Counts against the breaker? |
|---|---|---|---|
| Request is not valid | 400 `bad_request` | No | No |
| Request asks for streaming | 400 `streaming_not_supported` | No | No |
| Any other path or method, except the three pages of section 3.8 | 404 `unsupported_path` | No | No |
| Body too large | 413 `too_large` | No | No |
| Too many requests at once for the laptop's safety | 503 `safety_limit` | Yes | No |
| AEGIS is stopping | 503 `stopping` | Yes | No |
| AEGIS itself crashed on this request | 500 `internal_error`. If part of the reply was already written, the connection is closed instead | No | No |
| Needs more tokens than could ever be free | 413 `exceeds_token_limit` | No | No |
| Repeated tool calls | 429 `loop_detected` | No | No |
| Run budget used up | 429 `run_budget` | No | No |
| Run budget held by calls that are waiting or in progress | 429 `run_budget_reserved` | Yes | No |
| Too many runs tracked | 503 `too_many_runs` | Yes | No |
| Waiting line full | 503 `queue_full` | Yes | No |
| Breaker open (off by default) | 503 `circuit_open` | Yes | No |
| Retry allowance used up, chat or batch | 503 `retry_limit` | No | No |
| Retry allowance used up, agent | 503 `retry_limit` | Yes, after 5 s (a setting) | No |
| Deadline passed while waiting | 504 `deadline` | No | No |
| Deadline passed during the call | 504 `deadline` | No | No, the app chose the deadline |
| Client left | Nothing, logged as `client_left` | - | **No** |
| Provider said 429 | The provider's answer, after any retry | Yes | No, it pauses new starts instead |
| Provider said anything else, such as 400, 401, 403, 404 or 413 | The provider's answer | Unchanged | No |
| Provider said 500, 502, 503 or 504 | The provider's answer, after any retry | Yes | **Yes** |
| Provider sent an error inside a 200, with a code from 400 to 599 | The provider's answer with its 200, after any retry | The app has to look inside | As that code would |
| Provider sent an error inside a 200 without a usable code | The provider's answer with its 200 | The app has to look inside | **Yes** |
| Could not connect, or connection dropped before the whole answer arrived | 502 `provider_unreachable` | Yes | **Yes** |
| The whole call took longer than AEGIS's own time limit *(start: 60 s)* | 504 `provider_timeout` | No | **Yes** |
| Provider's answer larger than the limit | 502 `provider_answer_too_large` | No | No |

A test counts as neither success nor failure if it was cancelled, ran into the deadline of the app, got a 429 or an answer that is too large, or if AEGIS crashed. Its role passes to the next request.

**A crash is logged with its function and line number.** The crash text is never logged, because it could hold a key or part of a prompt.

Cancellation is on by default. A setting turns it off, which target 3's comparison needs.

## 5. Labels and integration guide

The README has a short version of this section.

1. Change the app's base URL to `http://127.0.0.1:8080/v1`. Nothing else is required.
2. **Batch jobs must be labelled** with `X-Aegis-Priority: batch`. Without a label they are treated like live chat and can slow down real users.
3. Agents should send `X-Aegis-Priority: agent`, and one `X-Aegis-Run-Id` for each run. Without a run ID there is no run budget.

Unlabelled requests count as `interactive`, so changing the base URL never slows live users. That default is a setting. Unlabelled requests are counted in the metrics and marked in the logs, so a forgotten batch job shows up. Tenants named in the settings are counted one by one, all others together; the log has every name.

**Setting the priority without changing the app's code.** Put the tenant's name in the base URL and give that tenant a priority in the settings file:

- The batch job uses `http://127.0.0.1:8080/t/reports/v1`.
- The settings say that tenant `reports` is `batch`.

Most apps already let you set the base URL, so this needs no code change. A header still wins if both are present: if the tenant comes from a header, that tenant's priority applies. A priority from the settings file counts as a label. Giving each tenant its own key would also work, but AEGIS would then have to manage keys.

## 6. Checks by hand

**Does batch ever stall for more than 15 seconds?** The worst case adds up as follows:

| Step | Longest time |
|---|---|
| Wait until batch is overdue | 5.0 s |
| Overdue agents go ahead | 2.4 s |
| Wait for a free place | 2.0 s |
| Wait for 1,200 tokens at 1,900 a second, starting from an empty tank | 0.6 s |
| The answer itself | 4.5 s |
| **Total** | **14.5 s** |

**Rechecked with the 9,500 tank: still 14.5 s.** The sum already starts from an empty tank, so the tank's size does not change it. A 1,200-token batch request is well under the 5,500 limit. The sum is also cautious: the tank refills while a request waits for a place, so counting those waits together gives about 13.5 s.

The result depends on four things:

- **Overdue work may use the tokens kept for chat.** If it had to leave the 4,000, the total would be 16.6 s and miss the target.
- **Agent requests stay small.** The 2.4 s is 2.0 s for a place and 0.4 s for a 700-token agent request. Above about 1,650 tokens the cautious sum passes 15 s. Agent conversations grow, so this can happen.
- **The batch request is not abandoned after it starts.** If it is, the 5 s clock has restarted but nothing finishes. With no other batch request running, the gap could reach about 20 s. The scenario has 5% of batch clients leaving, so this can happen too.
- **The provider runs at full speed.**

So 14.5 s is an estimate for the normal case, not a guarantee.

**Tested on 2026-12-24 with a stand-in for the token budget.** The real scheduler ran with a hand-moved clock, a tank that starts empty and refills at 1,900 a second, the simulated provider's answer times and chat that never stops. Each figure is the longest gap between finished batch requests in 210 runs of 5 minutes. "Before" is without the early turn, with the same random seeds.

| Case | Batch requests at a time | Before | With the early turn |
|---|---|---|---|
| Agent requests of 700 tokens | 1 | 10.94 s | 10.94 s |
| The same | 26 | 10.65 s | 10.65 s |
| Agent requests of 1,642 tokens | 1 | 10.98 s | 10.98 s |
| Agent requests of 2,500 tokens | 1 | 11.43 s | 11.43 s |
| Agent requests of 5,500 tokens | 1 | 13.01 s | 13.01 s |
| The same | 26 | 13.01 s | 13.01 s |
| Every other batch client leaves, agents 700 | 1 | 20.81 s | **15.06 s** |
| The same | 26 | 12.54 s | 10.65 s |
| Every other batch client leaves, agents 5,500 | 1 | 22.47 s | **17.19 s** |
| The same | 26 | 15.79 s | 13.01 s |

**Tested again later that day with the real budget.** Same seeds. The stand-in kept every reservation in full. The real budget has the 9,500 limit and corrects each estimate, so chat and batch get tokens back. With the stand-in, the new code gives exactly the figures above.

| Case | Batch requests at a time | Stand-in | Real budget | Chat waited, p95: stand-in / real budget |
|---|---|---|---|---|
| Agent requests of 700 tokens | 1 | 10.94 s | 10.94 s | 4.72 / 3.81 s |
| The same | 26 | 10.65 s | 10.65 s | 4.93 / 3.86 s |
| Agent requests of 1,642 tokens | 1 | 10.98 s | 10.94 s | 5.00 / 3.84 s |
| Agent requests of 2,500 tokens | 1 | 11.43 s | 11.05 s | 5.45 / 3.90 s |
| Agent requests of 5,500 tokens | 1 | 13.01 s | 12.34 s | 7.03 / 5.25 s |
| The same | 26 | 13.01 s | 12.34 s | 7.46 / 5.51 s |
| Every other batch client leaves, agents 700 | 1 | 15.06 s | **15.06 s** | 4.93 / 3.74 s |
| The same | 26 | 10.65 s | 10.65 s | 5.13 / 3.88 s |
| Every other batch client leaves, agents 5,500 | 1 | 17.19 s | **16.50 s** | 7.46 / 5.59 s |
| The same | 26 | 13.01 s | 12.34 s | 7.66 / 5.87 s |

**And with 3 places kept for chat, the default since then:** every figure is the same as with 4. In this test chat is always waiting, so agents and batch start only on overdue turns, and those may take a kept place. The number of kept places therefore cannot matter here, and this test does not show what it does. In a separate check with 2 chat requests a second, it did change how often agents and batch started, and the longest gap of each case was still the same with 3 as with 4.

- **These figures come from a random search. They are not a proof,** and a worse case may exist.
- **Large agent requests stayed under 15 s.** The sum above is too cautious: the tank refills while a request waits for a place.
- **Known limit:** with one batch request at a time and clients that leave, the gap can pass 15 s. The time of the abandoned answer is lost, and there is no other batch request that could finish meanwhile. If two clients in a row leave, the gap grows further.
- **Cost for chat.** In the runs where clients leave, the p95 of chat's waiting time rose by 0.2 to 0.4 s (for example from 7.03 to 7.46 s) and chat started 2 to 5% fewer requests. The other runs did not change. In all these runs 10 chat requests are always waiting, so the waiting times themselves say nothing about normal traffic.

**Does batch get half the leftover room?** Chat uses about 800 tokens a second and the healthy agents about 450, so about 750 of the provider's 2,000 are left. Half is 375. Batch should get about 2.3 places, which gives about 610 a second.

**Is there room for chat?** Two requests a second at about 1.5 s each fill about 3 of the 7 places on average.

**Does chat recover within 10 seconds after the bad period?** Yes in the simulation, with the breaker off or on. Recovery is the time from the end of the bad period until chat is due that is answered on the app's first try, together with the four after it. These are not results of a real run.

- **Breaker off, the default:** 0.03 / 0.44 / 2.19 s with seeds 100 to 159, and 0.01 / 0.44 / 4.11 s with seeds 200 to 259 (lowest / middle / highest).
- **Only with the breaker switched on:** by hand, at most 3 s for the open breaker, plus two chat tests of about 2 s each, makes about 7 s. In the simulation with seeds 100 to 159 the breaker closed 1.8 to 7.3 s after the bad period, and chat recovered after 0.06 / 3.99 / 7.55 s. With seeds 200 to 259 it was 0.04 / 3.86 / 9.16 s.

These are estimates. What was measured since then is in `results/COMPARISON.md`.

**What the limit on repeats and the breaker cost and save.** Simulated on 2026-12-25: the real AEGIS code and the frozen load, with a played provider and fake time, seeds 100 to 159. **These are not results of a real run.** For seed 101, "before" gives the 41 answered and 17 failed chat requests of the real trial. Each cell shows lowest / middle / highest, then seed 101.

| | Before | Limit on repeats, no breaker | Both |
|---|---|---|---|
| Chat answered, 70 to 100 s | 23 / 38 / 55, 41 | 20 / 29.5 / 42, 32 | 20 / 29.5 / 57, 27 |
| Chat recovery, answered on the app's first try | 0.03 / 0.44 / 2.19 s, 0.17 s | 0.03 / 0.44 / 2.19 s, 0.17 s | 0.06 / 3.99 / 7.55 s, 4.51 s |
| Repeats divided by originals | 17.5 / 25.1 / 33.0%, 28.5% | 6.7 / 7.1 / 7.8%, 7.3% | 0.6 / 2.2 / 4.1%, 2.2% |
| Calls to the provider while it was failing | 116 / 150.5 / 200, 163 | 104 / 125 / 160, 136 | 18 / 21 / 39, 19 |
| Runs in which a healthy agent was told to stop | 0 of 60 | 60 of 60 | 2 of 60 |
| Runs with chat p95 over 3.9 s, twice the unloaded value of seed 101 | 0 of 60 | 0 of 60 | 7 of 60 |
| Runs with a chat refusal counted outside 70 to 100 s | 0 of 60 | 0 of 60 | 8 of 60 |

- **The limit on repeats causes the loss of chat answers.** The breaker does not add to it. It saves most of the calls and slows down recovery.
- A rough model written before the code gives nearly the same figures.

## 7. How each target is tested

| Target | Test | Built or measured on |
|---|---|---|
| 1. Chat stays fast | Main scenario, 3 seeds: chat alone, all traffic without AEGIS, all traffic with AEGIS. Timed from each request's scheduled arrival | Baseline: 2026-12-24. Comparison: 2026-12-27 |
| 2. Chat not turned away | Same runs. Count 429, 503 and 504 for chat outside the reported bad period | Same |
| 3. Cancelled within 1 s | Same traffic with cancellation on and off inside AEGIS. Compare the leaving time with the provider's stop time. Small test: a client that leaves the queue is never sent | 2026-12-24 |
| 4. Agent budget | Main scenario for calls. Separate test with 4 calls at once and input estimates that are too low, for tokens | 2026-12-24 |
| 5. Loop detection | Table of conversations: grown messages, reordered arguments, 4 repeats then a change, same tool with new arguments. Then the main scenario | 2026-12-24 |
| 6. Retries | The provider counts request IDs it has seen before. Also reports breaker refusals and recovery time | 2026-12-25 |
| 7. Added delay | Light traffic, short and long conversations, timed with the Windows high-resolution counter | 2026-12-27. Again with the metrics: 2026-12-29 |
| 8. Batch progress | Main scenario: the provider's token counts and batch finishing times | 2026-12-27 |

Each decision package also has small tests with a hand-moved clock. The examples in section 3 become test cases. Three more are needed:

- **Retries of unsent requests:** refused then retried, refused twice, left the queue then retried, sent then retried, two identical requests with one refused, entry expired, memory full.
- **Tank:** starts at 9,500, never goes above it, and refuses to start with bad settings.
- **Requests that never fit:** exactly at the limit and one token over, for each priority.

> **Go in plain words: table-driven test.** One test runs through a list of cases, each with an input and the expected result. Adding a case means adding a row.

**What the test tools must do**

- The load generator marks retries the way the OpenAI SDK does, in every run, and respects `Retry-After`. Otherwise refused batch workers would hit the 5,000 cap.
- Its batch requests set `max_tokens`. Some chat requests leave it out, as real apps do.
- A comparison run in which AEGIS answered `safety_limit` even once is not valid and is not used.
- Its retries send exactly the same body. The request ID that the simulated provider counts goes in a header.
- Its agent conversations stay under 5,500 tokens including the answer, or AEGIS would refuse them for size.

## 8. Known limits

- One provider call may take 60 s in all, waiting and answer together. Slow models may need a higher value. It is a setting. A longer deadline, such as 300 s for batch, does not extend a single call.
- **A connection that dies unnoticed can make one user wait about 19 s, or until the deadline.** This holds for the default settings. AEGIS limits connecting and the certificate check to 10 s each, but not the wait for an answer on a connection that is already open. Only `provider_timeout` and the deadline end that wait.
  - It was seen in 2 of 42 real calls that followed an earlier one, after 19.0 s each and 22 to 31 s without traffic. **The cause is not proven:** AEGIS did not log it then.
  - A shorter `idle_connection_timeout` is expected to make it rarer, because AEGIS then opens a new connection sooner. **That was not shown,** and 2 failures are too few to show it. The settings for real providers use 10 s; the default is still 30 s.
  - A second try may follow, but only if the allowance has 1 saved up and the deadline leaves time. The user then waits about 19 s, up to 0.5 s more, and the second call. If that hangs too, chat gets 504 `deadline` at 30 s.
- AEGIS uses HTTP/1.1 with every provider, also with those that offer HTTP/2.
- **An app that looks at the status alone takes an error inside a 200 for a good answer,** because AEGIS passes it on unchanged.
- AEGIS asks for answers that are not compressed, so they take more room on the way. If a provider compresses one anyway, the app gets it unchanged, the reservation is kept in full and a warning is logged.
- Images inside a request count as text, so their estimate is far too high. Such a request can get 413 although the provider would accept it.
- **The breaker is off by default, so AEGIS does not protect a failing provider much.** It sent about 6 times as many calls to it in the simulation: 126 against 21 (middle values). A provider that hangs, one that gets worse from extra calls, and apps that free their connection while they wait were not tested. The breaker may be worth switching on there.
- **How often the simulation misses targets 1, 2, 6 and 8 with the defaults:** in 0 of 60 seeds from 100 to 159, and in 0 of 60 from 200 to 259. With the breaker on it was 14 and 13 of 60. These are not real runs.
- **Some chat due just before the bad period fails with the provider's 500.** With the defaults this happened to 9 requests in 6 of 60 runs, and to 10 in 8 of 60. Target 2 does not count them, because they are not refused for lack of room.
- **Fewer chat users get an answer from 70 to 100 s than without the limit on repeats:** 29.5 against 38, and 29 against 37.5 (middle values).
- **An agent can hide repeats by beginning a turn again.** Counted as repeats, they bring the defaults from 7.0% to 8.2% (middle value), and to 8.9% in the worst of 120 runs.
- **The simulation is not perfectly repeatable.** When two things happen at the same moment, chance decides their order. In 7 repeats of 60 seeds, 3 single runs differed slightly. No target and no stopped agent changed.
- **The breaker needs traffic.** With fewer than 10 results in 60 s it never opens.
- **If the provider hangs and every client leaves before a time limit, the breaker does not open,** because nothing counts as a failure.
- **When switched on, the breaker makes recovery slower in the simulation.** The simulated provider does not get worse from heavy retrying, so no test here can show the benefit of holding back.
- **After the breaker closes, chat it had refused comes back almost together.** Agents and batch hold up to 4 of the 7 places by then. With the breaker on, in 7 of 60 simulated runs chat waited so long after 100 s that its p95 in the counted part was over twice the unloaded value (target 1).
- **Chat that is due just before the bad period can be refused.** With the breaker on, in 8 of 60 simulated runs, requests due from 69.5 to 70 s ran into it. They count as outside the bad period (target 2).
- **A final `retry_limit` can end a healthy agent's run:** in 2 of 60 simulated runs with the breaker, and in all 60 without it. That is why it is temporary for agents. With `agent_retry_after` set to 0 it is final again.
- **Where the values come from.** The maximum of 20 saved repeats, the 10 kept for chat, the longer `Retry-After` and the other new values were chosen with a rough model on seeds 100 to 159, before the trial. Seeds 1 to 3 were not used.
- **An agent that begins a turn again under a new request ID counts as an original,** so it can hide repeats. The number is reported beside target 6.
- A request refused with `safety_limit` is not remembered as unsent, because its body was never read. Its retry counts as a repeat.
- **Target 4 for tokens is not fully met.** Two cases still go over the run budget by more than one request, both with 4 calls at once and input that is badly underestimated. The figures are from a test with an estimate of 1,000 tokens in and 100 out. They show the worst case found: tokens over the budget, and the same divided by the largest single request.

| Real input, times the estimate | Estimate never raised | Raised, same kind of text throughout | Raised, the first 4 calls use up the whole budget | Raised, the text changes near the end |
|---|---|---|---|---|
| 1 | 0 | 0 | 0 | 0 |
| 1.33 | 1,300 (0.91) | 330 (0.23) | 1,320 (0.92) | 1,320 (0.92) |
| 2 | 4,000 (**1.90**) | 1,000 (0.48) | 4,000 (**1.90**) | 4,000 (**1.90**) |
| 4 | 12,000 (**2.93**) | 3,000 (0.73) | 12,000 (**2.93**) | 12,000 (**2.93**) |

- A run that had an odd answer can be made to send one call at a time near the end of its budget.
- `added_limit_field` is one setting for all models. If an app uses models that need different fields, it has to set its own limit.
- A run that is silent for 30 minutes and then goes on gets a fresh budget. Run IDs are trusted, so an agent that changes its ID also gets one, and a tenant that invents many IDs can fill the list of runs.
- An agent that repeats a pair of calls is not caught by the loop check, also when both are in one message.
- One AEGIS process. Budgets and queues are kept in memory and are lost on restart.
- `POST /v1/chat/completions` is the one supported call. Others get 404, except the pages of section 3.8.
- **Delay with the metrics and the two fixes of 2026-12-28:** p95 of 1.615 to 4.088 ms, against 1.618 to 2.295 ms published for the version before. The highest is much closer to the limit of 5 ms. The test cannot tell the metrics from the fixes, and the cause was not found.
- **No page read met a request at the same moment in that test,** so what it does to such a request was not measured.
- The counters are kept in memory and begin at zero when AEGIS starts.
- Anyone who can use this computer can open the pages. There is no password.
- No streaming. Answers arrive in one piece (section 9, decision 5).
- One provider at a time, with no switching to a second.
- Labels are trusted. An app can call itself `interactive`.
- Retries that an app does not mark cannot be recognised, so the 10% limit does not cover them.
- One request can reserve at most the tank size, or the tank minus the chat reserve for agents and batch. Long conversations and large `max_tokens` values are refused on providers with small limits.

## 9. Decisions

Agreed on 2026-12-23.

1. A default `max_tokens` is added to agent runs alone. Other requests stay unchanged, with 1,024 used as the estimate.
2. A new user message resets the loop count, as a setting.
3. The tenant can be named in the base URL.
4. Retries sent by apps count towards the 10% limit when they are marked.
5. Streaming requests are refused with a clear reason. Decided again on 2027-01-01: streaming stays out and is a known limit. Answers arrive in one piece, and adding it would need new design and new measurements.
6. The simulated provider charges tokens up front and returns the unused part.

Agreed on 2026-12-26, after the simulations in section 3.7.

7. The circuit breaker is off by default. It stays built, tested and available as a setting. The random extra on its `Retry-After` stays off too.
8. `retry_limit` is temporary for agents, with a fixed `Retry-After` of 5 s, and final for chat and batch. A refused repeat stays a repeat.

Agreed on 2026-12-28, for the metrics page.

9. The pages use the same port as the apps, not a second one.
10. Run IDs stay in the log and never appear in the metrics. Tenants not named in the settings are counted together.
11. The safety limit stays at 280.
12. Two fields are added to the log: `provider_ms` and `first_provider_ms`.
