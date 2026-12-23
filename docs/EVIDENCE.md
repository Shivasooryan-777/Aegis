# AEGIS: Evidence

AEGIS is a small traffic controller that sits between an AI application and its LLM provider. This document checks whether the problems it targets are real, and what existing tools already do about them.

Researched on 2026-12-23. Every link below was opened that day.

## 1. Summary

| Problem | Is it real? | Do existing tools cover it? |
|---|---|---|
| 1. Batch or eval jobs hurt live traffic | **Weak** (borderline). Contention is well reported, but I found no named team describing a batch job using up a hosted provider's limit and breaking live chat | Partly. LiteLLM's reserved shares need a paid licence, and its free priority queue has a reported gap |
| 2. Agents loop and overspend | **Strong** | Budgets: yes. Loop detection: in agent SDKs, not found in the gateway docs I read |
| 3. Retries make provider outages worse | **Weak** for LLM providers, well proven for services in general | Mostly. Retries and circuit breakers are common |
| 4. Requests run after the caller gave up | **Strong** | Partly. LiteLLM has it for non-streaming calls, off by default |

**Recommendation:** lead with priority under a shared limit, cancellation, and agent loop stopping. Priority is a judgement call, because its direct evidence is thin. Treat retry control as necessary, not as the headline.

### How verdicts were set

- **Strong:** at least 3 independent direct reports from LLM applications.
- **Weak:** fewer than 3 that match the problem as stated, or mostly vendor posts, feature requests or non-LLM cases.
- **Not found:** no direct report that I could open.

Issue reports are the author's own account. I did not reproduce any of them.

## 2. Batch or eval jobs hurting live traffic

| Date | Example | What it shows |
|---|---|---|
| 2025-12-17 | [LiteLLM #18128](https://github.com/BerriAI/litellm/issues/18128) | An operator of a shared internal sandbox says one heavy user, such as an evaluation script, clogs the queue for everyone else. Their own hardware, not a hosted limit |
| 2026-11-04 | [LiteLLM #50054](https://github.com/BerriAI/litellm/issues/50054) | Measured on a local model: a high-priority request took 86.7 s behind 40 batch requests, against 2.2 s alone. With a concurrency cap it got a 429 instead. A test for a feature request, not an incident |
| 2026-11-30 | [opencode #67270](https://github.com/anomalyco/opencode/issues/67270) | A background summary and the user's own step compete for one local slot. The user's step fails after about 10 to 15 rejections. Seen 5 times in 11 hours |
| 2026-10-27 | [Unown #29](https://github.com/kanishka-namdeo/Unown/issues/29) | The project owner reports background learning jobs starving an interactive session on a metered, concurrency-limited provider |
| 2026-04-24 | [gobifrost #31](https://github.com/gobifrost/bifrost/issues/31) | A backfill of 1,991 runs hit the provider's request limit and about 525 runs failed for good. The harm reported is to the backfill itself, not to live users |

**Verdict: weak (borderline).** Work competing for shared capacity is clearly real. The exact story (a batch job uses up a hosted provider's rate limit and live users fail) is common in advice posts but thin in direct reports:

- [A blog post on eval suites starving live traffic](https://tianpan.co/blog/2026-06-03-your-eval-suite-is-a-production-workload-when-nightly-tests-starve-live-traffic) (2026-06-03) tells this exact story, but names no team and gives no source. I did not count it.
- [GitLab incident 21672](https://gitlab.com/gitlab-com/gl-infra/production/-/work_items/21672) (2026-03-31, read through GitLab's public API) shows one traffic source using up a shared Anthropic quota and hurting other users. The cause was trial-account abuse, not batch work.
- The mechanism is documented: OpenAI says [model limits apply to organizations and projects](https://developers.openai.com/api/docs/guides/rate-limits.md).

**Evidence against:** OpenAI's Batch API has its own queue limit, so a team that uses it avoids much of this. The problem remains for jobs that call the normal endpoint.

**What tools do**

- **LiteLLM, reserved shares:** [priority reservation](https://docs.litellm.ai/docs/proxy/dynamic_rate_limit) splits a model's token and request limits by priority once it is busy. Marked beta, and needs an Enterprise licence.
- **LiteLLM, priority queue:** [request prioritization](https://docs.litellm.ai/docs/scheduler) is marked "Beta feature. Use for testing only". #50054 reports it has no effect when the backend is the bottleneck.
- **Red Hat OpenShift AI (llm-d):** [flow control](https://docs.redhat.com/en/documentation/red_hat_openshift_ai/3.6/optimize-flow_control_overview) has priority tiers, a low tier for batch and fairness between tenants. It is for model servers you run yourself.
- **Envoy AI Gateway (now Agent Router):** [QuotaPolicy](https://aigateway.envoyproxy.io/docs/capabilities/traffic/quota-policy) sets token quotas and returns 429. I found no priority queue on that page.
- **Portkey:** [budget and rate limits per key](https://portkey.ai/docs/product/administration/enforce-budget-and-rate-limit.md), on Enterprise and some Pro plans. I found no priority feature on that page.

## 3. Agents looping and overspending

| Date | Example | What it shows |
|---|---|---|
| 2025-12-31 | [Claude Code #15909](https://github.com/anthropics/claude-code/issues/15909) | A sub-agent ran the same failing command over 300 times in about 4.6 hours, using about 27 million tokens |
| 2026-02-14 | [Agent doom loop, Medium](https://medium.com/@dzianisv/vibe-engineering-agent-doom-loop-6158dff417be) | A developer reports losing $250 overnight to agents calling the same to-do tool. Also filed as [opencode #13511](https://github.com/anomalyco/opencode/issues/13511) |
| 2026-05-18 | [Claude Code #60221](https://github.com/anthropics/claude-code/issues/60221) | An error message was fed back as a prompt, and the loop used up the session's tokens in under 10 minutes |
| 2026-08-27 | [opencode #45442](https://github.com/anomalyco/opencode/issues/45442) | 364 identical `grep` calls over about 50 minutes, found by reading the database by hand |
| 2026-04-13 | [Stuck loop detection, dev.to](https://dev.to/deenuu1/stuckloopdetection-how-we-stopped-an-agent-burning-12-on-47-identical-calls-52ac) | 47 reads of the same file overnight for $12. The author is promoting their own library |

**Verdict: strong.** Independent reports with counts and durations.

**Limits of this evidence**

- Nearly all of it is coding agents used by one person, not agents inside a product. That is not quite the target user of AEGIS, an engineer or small team running an AI feature for real users.
- The direct costs reported are modest ($12 and $250). I did not use larger figures from posts I could not trace.

**What tools do**

- **LiteLLM:** [agent iteration budgets](https://docs.litellm.ai/docs/a2a_iteration_budgets) cap calls and dollars per session, using a trace ID header. This is very close to the AEGIS run guard. [#43190](https://github.com/BerriAI/litellm/issues/43190) reports that agents sharing a trace also share one counter.
- **Cloudflare AI Gateway:** [policies](https://developers.cloudflare.com/ai-gateway/features/policies/) set spend limits, which can be split by a metadata value you send.
- **Bifrost (Maxim):** [budgets](https://docs.getbifrost.ai/features/governance/budget-and-limits) per customer, team and virtual key.
- **Loop detection in agent SDKs:** [OpenRouter Agent SDK](https://openrouter.ai/docs/agent-sdk/call-model/doom-loop-detection) (off by default) and [Pydantic AI](https://pydantic.dev/docs/ai/harness/detect-loops/index.md). I did not find it in the gateway docs I read, but one search is not proof that it is missing.

**What this means for detection.** In most of the reports above, the repeated part is the *tool call*. An agent normally adds each call and result to its history, so the messages differ every time. A check for identical messages would probably miss these loops, so detection should compare tool calls. This is my reasoning from how agents work, not something I tested.

## 4. Retries making provider outages worse

| Date | Example | What it shows |
|---|---|---|
| 2026-08-17 | [GitHub incident report](https://www.githubstatus.com/incidents/zkxwbgr0cnmx) | A client retry bug raised Copilot Token Service traffic from 7-9K to 70-100K requests per second and delayed recovery. This is the login service for an AI product, not a model API |
| 2026-07-20 | [FailureAtlas, arXiv 2607.17525](https://arxiv.org/html/2607.17525v1) | After a brief provider 502, 100 parallel evaluation agents retried on the same fixed interval. They filled the rate limit each time and 25% of requests failed for good |
| 2026-07-05 | [worldmonitor #4896](https://github.com/koala73/worldmonitor/issues/4896) | The owner found that a provider outage bypasses a cooldown: about 28 calls a day instead of about 7 a week. Small, and found by reading the code |
| 2026-11-17 | [LiteLLM #52335](https://github.com/BerriAI/litellm/issues/52335) | Two stacked retry loops: `num_retries=3` sends 7 requests on a 500 error. A reproduced bug, with no outage involved |
| 2026-10-02 | [LiteLLM #44180](https://github.com/BerriAI/litellm/issues/44180) | Same kind of stacking on the Azure route: 16 requests for one failing call |

**Verdict: weak for LLM providers.** One case (FailureAtlas) matches directly. GitHub's report proves the mechanism at large scale, and [GitHub's follow-up](https://github.blog/news-insights/company-news/the-august-17-outage-and-the-work-ahead/) (2026-08-20) commits to retry limits and retry budgets. That supports the AEGIS design.

**Evidence against:** I read four OpenAI incident write-ups ([2024-08-16](https://status.openai.com/incidents/01JMYB4QKS6C5AQVW4069X4T8T/write-up), [June 9-10, year not shown](https://status.openai.com/incidents/01JXCAW3K3JAE0EP56AEZ7CBG3/write-up), [2026-03-04](https://status.openai.com/incidents/01KJXQDJ6P1CG5YNXKZRY2H6RX/write-up), [2026-06-02](https://status.openai.com/incidents/01KT5XJ5ATD6RMYP908WS69FVD/write-up)). None of them mentions retries. A small team's retries will not worsen a large provider's outage. The realistic harm is to the team itself: wasted quota, extra cost and slower recovery.

**What tools do**

- **Portkey:** [retries](https://portkey.ai/docs/product/ai-gateway/automatic-retries) with backoff and optional `Retry-After`, and a [circuit breaker](https://portkey.ai/docs/product/ai-gateway/circuit-breaker), on all plans. If every target is failing, the breaker is bypassed, so with one provider it does not stop calls.
- **LiteLLM:** [retries and cooldowns](https://docs.litellm.ai/docs/proxy/reliability) for failing deployments.
- **Envoy Gateway:** the [API reference](https://gateway.envoyproxy.io/docs/api/extension_types/) lists a retry budget as a percentage, which is the same idea as the AEGIS 10% limit.
- **Kong:** [AI Proxy Advanced](https://developer.konghq.com/plugins/ai-proxy-advanced/) has retries and a circuit breaker. Paid.
- **Cloudflare:** [up to five retries](https://developers.cloudflare.com/ai-gateway/configuration/request-handling/) with backoff.
- **Bifrost:** [retries and fallbacks](https://docs.getbifrost.ai/features/retries-and-fallbacks) with backoff.

## 5. Requests running after the caller gave up

| Date | Example | What it shows |
|---|---|---|
| 2025-08-27 | [Vercel AI #8325](https://github.com/vercel/ai/issues/8325) | A stream was aborted after about 200-400 tokens but billed for about 13,000. Still open |
| 2026-08-17 | [LiteLLM #37140](https://github.com/BerriAI/litellm/issues/37140) | The backend ran 67 s after the client left. A LiteLLM collaborator reproduced it on 2026-12-17 with default settings |
| 2026-10-22 | [LiteLLM #47896](https://github.com/BerriAI/litellm/issues/47896) | A gateway cuts long calls at 300 s, the upstream call finishes at full cost, then the client retries and pays again |
| 2026-12-14 | [LiteLLM #58558](https://github.com/BerriAI/litellm/issues/58558) | Hanging up on a non-streaming call leaves the GPU busy until the answer is finished |
| 2024-11-06 | [vLLM #10087](https://github.com/vllm-project/vllm/issues/10087) | A maintainer reports that adding middleware stops the model server from noticing that a client has left |

**Verdict: strong.** Independent reports across three projects, one confirmed by a collaborator, over two years.

**What tools do**

- **LiteLLM:** [`cancel_on_disconnect`](https://docs.litellm.ai/docs/proxy/config_settings) covers non-streaming calls and is **off by default**. [#42222](https://github.com/BerriAI/litellm/issues/42222) (closed) reported cancellations being counted as provider failures, which took healthy deployments out of use.
- **OpenRouter:** [aborting a stream](https://openrouter.ai/docs/api-reference/streaming) stops processing and billing for supported providers. The page describes this for streaming requests.
- **TrueFoundry:** [handles cancelled streams per provider](https://www.truefoundry.com/docs/ai-gateway/stream-disconnect-cost-accounting.md).
- **Portkey:** [request timeouts](https://portkey.ai/docs/product/ai-gateway/request-timeouts.md) end slow requests. That page does not mention clients that disconnect.

**Two warnings for AEGIS**

1. Cancelling may not save money. TrueFoundry states that OpenAI bills the full completion even when a stream is cancelled, while Azure OpenAI and Vertex AI do not bill it. This is one vendor's claim. Claim freed capacity, and claim savings solely where measured.
2. A cancelled call must not count as a failure in the circuit breaker (the #42222 bug).

## 6. What to lead with

1. **Priority under a shared limit.** This is a judgement call. The evidence for the exact story is thinner than for problems 2 and 4, but the available answers are the least complete: a paid feature, or a beta queue with a reported gap. It is also the easiest to show in a before and after test. The risk is that we solve something few small teams report.
2. **Deadlines and cancellation, on by default.** Strong evidence, small to build in Go, and a clear contrast with a default-off setting.
3. **Agent loop stopping, by comparing tool calls.** Strong evidence. LiteLLM already has per-session budgets, so loop detection is the part worth showing.
4. **Retry limit and circuit breaker.** Keep it, because AEGIS must not cause the problem itself. Do not headline it.

## 7. Gaps in this research

- One session of searching in English. GitHub's search limit blocked some queries, so issue coverage is partial.
- "Not found on that page" means exactly that. I did not read every page of every tool's docs or test any tool.
- Dropped: a Vapi support thread about evals hitting 429s, because the page did not load the thread, and a dev.to outage post that returned 404.
- To firm up problem 1, ask two or three people who run an LLM feature whether a batch job has ever hurt their live traffic.
