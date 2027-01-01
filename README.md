# AEGIS

AEGIS is a small program that sits between an AI app and its provider, the company that runs the language model. It decides which request goes next.

**The problem.** A provider limits how much you may send per minute, and everything you run shares that limit. Say you have a help chat. Then a batch job starts to summarise 10,000 records, and an agent (a program that lets the model use tools step by step) gets stuck and repeats the same search. Now your chat users wait or get an error.

With AEGIS, chat goes ahead, the batch job uses what is left, and the stuck agent is stopped. Your app changes one setting: the address of the provider.

**Who it is for:** an engineer or a small team with an AI feature for real users. It is a small project, tested on one laptop, and not a product for production use.

## What was measured

Chat, a batch job and four agents shared one provider for 2 minutes. In every run it fails most calls for 20 seconds: the outage. The same traffic ran three times without and three times with AEGIS. The table shows the lowest and highest results.

**The provider is simulated.** One setting, at most 7 calls at once, was chosen knowing how it slows down. A real provider may behave differently.

| | Without AEGIS | With AEGIS |
|---|---|---|
| Chat: 95% of the answers came within (the "p95") | 7.497 to 10.321 s | **2.534 to 3.087 s** |
| Chat users turned away for lack of room | 11 to 15 of 157 to 165 | **0** |
| Calls by one agent beyond its budget of 30 | 30 | **0** |
| Calls by a stuck agent after 5 identical tool calls | 46 to 51 | **0** |
| Repeated requests, as a share of the original ones | 150.4 to 156.6% | **6.8 to 7.0%** |
| Batch items finished | **47 to 60** | 46 to 54 |
| Chat users answered during and just after the outage, of 52 to 59 | **32 to 40** | 28 to 35 |

The top two rows leave out the outage and the 10 seconds after it. The last row shows that time.

**What got worse**

- Fewer chat users got an answer during and just after the outage, in every repetition, because AEGIS refuses most repeats then.
- The batch job got less done.
- Chat is still slower than with the provider to itself: 1.273 to 1.542 times at p95.

Targets were fixed before AEGIS could control anything: **7 of 8 targets met, and target 4 for calls but not for tokens.** Target 4 says that an agent stays within its budget. Providers count text in tokens, short pieces of words. If AEGIS badly underestimates an agent's input, the agent can pass its token budget by up to 2.93 times its largest request (from a separate test, not from these runs).

These results and their conditions are in [COMPARISON.md](results/COMPARISON.md). They were measured with an earlier version. Since then, AEGIS also notices errors that a provider hides in a "successful" answer, logs why a connection failed, and has a status page. Version 0.1.0 adds a delay of 1.6 to 4.1 ms at p95 ([METRICS.md](results/METRICS.md)).

## Would a simple limit do?

Partly. A second test put AEGIS next to "chat first", a simple program with two rules: at most 7 calls at once, and waiting chat goes ahead. It used version 0.1.0, the same simulated provider and three new repetitions, on battery.

| | Chat first | AEGIS |
|---|---|---|
| Chat, p95, counted as above | 3.396 to 3.609 s | **2.485 to 2.763 s** |
| Repeated requests | 28.3 to 32.6% | **6.9 to 7.4%** |
| Steps done by the two healthy agents, of 56 | 7 to 8 | **29 to 32** |
| Batch items finished | **72 to 79** | 48 to 54 |
| Chat users answered during and just after the outage | **34 to 46** | 27 to 32 |

- **Chat and batch alone?** Chat first is simpler, gets you a long way, and is better at two things in this table.
- **Agents share the limit, or repeats and runaway agents matter?** Then AEGIS is worth its extra parts.

This advice is a judgement: traffic without agents was not tested. The order matters too. With the same limit but no priority, chat was slower than without any limit. Details: [PLAINCAP.md](results/PLAINCAP.md).

Other tools already offer some of this. LiteLLM has budgets per agent session, priorities (paid, or in beta), and cancelling when the user leaves (off by default). Portkey and Kong can pause calls to a failing provider. [EVIDENCE.md](docs/EVIDENCE.md) compares them, as of December 2026.

## Try it

You need [Go](https://go.dev/dl/) 1.27 or newer, and no API key.

```
git clone https://github.com/Shivasooryan-777/Aegis.git
cd Aegis
go run ./cmd/demo
```

The opening build can take a minute or so, and nothing is printed at first. The demo then takes about 2 minutes. It runs the simulated provider and AEGIS on your computer, sends the same small load without and with AEGIS, and prints a table and the address of the status page. It stops everything by itself, or sooner with Ctrl+C. If a port is in use, choose others with `-port` and `-provider-port`.

It is a demo, not a measurement, and it has no outage. It was tried on Windows, its tests also run on Linux, and for macOS the code was checked but never run.

## How it works

```mermaid
flowchart TD
    app["Your app: chat, batch job, agents"] --> read["Read the request"]
    read --> guard["Run guard"]
    guard --> repeats["Limit on repeats"]
    repeats --> line["Waiting line"]
    line --> send["Send to the provider"]
    send --> provider["LLM provider"]
    provider --> settle["Correct the estimate"]
    settle --> app
    guard -.->|refused, with a reason| app
    repeats -.->|refused, with a reason| app
    line -.->|refused, with a reason| app
```

- **Read:** who is calling, how urgent is it, and how many tokens will it need?
- **Run guard:** stops an agent that is over its budget or repeats the same tool call.
- **Limit on repeats:** lets through about one repeat for every ten original requests.
- **Waiting line:** chat goes ahead, but whoever has waited 5 seconds goes next. A request starts when a place and enough tokens are free.
- **Send:** the call ends at once if the user leaves.
- **Correct the estimate:** counts the tokens that were really used.

Every decision is logged with its reason, never with the text or the key. More: [DESIGN.md](docs/DESIGN.md).

## Use it with your app

1. Start AEGIS: `go run ./cmd/aegis -config my-settings.json`. Without a settings file, it expects the simulated provider. [aegis.example.json](aegis.example.json) lists all settings with their defaults, and one example tenant.
2. Change the app's base URL to `http://127.0.0.1:8080/v1`.
3. **Label batch jobs.** Without a label they are treated like live chat.
4. Let each agent send one run ID for all calls of a run.

| Header | Meaning | Without it |
|---|---|---|
| `X-Aegis-Priority` | `interactive` (live chat), `agent` or `batch` | `interactive` |
| `X-Aegis-Run-Id` | Groups the calls of one agent run | No run budget |
| `X-Aegis-Tenant` | Who is calling, for fair sharing | `default` |
| `X-Aegis-Deadline-Ms` | How long the caller will wait | 30 s for chat, 2 min for agents, 5 min for batch |

No way to add headers? [DESIGN.md](docs/DESIGN.md#5-labels-and-integration-guide) shows how to use the address instead.

[examples/openai_sdk.py](examples/openai_sdk.py) uses the OpenAI SDK for Python. It was tested with version 3.77.0 of the SDK and the simulated provider, not with a real one.

```python
# Three kinds of request through AEGIS, sent with the OpenAI SDK.
# Without an API key: start "go run ./cmd/mockprovider" and "go run ./cmd/aegis"
# in two other terminals. Then: pip install openai, and run this file.
import os

from openai import APIStatusError, OpenAI

client = OpenAI(
    base_url="http://127.0.0.1:8080/v1",  # AEGIS instead of the provider
    api_key=os.environ.get("PROVIDER_API_KEY", "none"),  # AEGIS passes it on
)
model = os.environ.get("MODEL", "simulated")


def ask(text, headers=None):
    try:
        answer = client.chat.completions.create(
            model=model,
            messages=[{"role": "user", "content": text}],
            max_tokens=200,
            extra_headers=headers,
        )
        choice = answer.choices[0]
        print(choice.finish_reason, "|", (choice.message.content or "(empty)")[:60])
    except APIStatusError as error:  # refused by AEGIS or by the provider
        print("refused:", error.status_code, error.code)


# Live chat needs no label.
ask("How do I reset my password?")
# A batch job must say so, or it is treated like live chat.
ask("Summarise record 17.", {"X-Aegis-Priority": "batch"})
# An agent sends one run ID for all calls of one run. The budget belongs to it.
ask("Plan the next step.", {"X-Aegis-Priority": "agent", "X-Aegis-Run-Id": "run-42"})
```

**Settings for a real provider.** Start from [the file for Groq](scenarios/aegis-real-groq.json), [OpenRouter](scenarios/aegis-real-openrouter.json) or [Gemini](scenarios/aegis-real-gemini.json), and enter your account's limits. They were made for a small check, so raise `default_answer_tokens` from 64 for real answers. The app sends its key as usual, and AEGIS passes it on.

## The status page

`http://127.0.0.1:8080/status` shows what AEGIS is doing, and `/metrics` has the numbers for monitoring tools. Both pictures come from one trial run with the simulated provider.

![Status page with chat, agents and batch sharing the provider](docs/images/status-normal.png)

*About a minute into the run: no chat request has failed or been refused.*

![Status page with failed and refused chat requests](docs/images/status-after-outage.png)

*Just after the outage: 41 chat requests failed at the provider, and AEGIS refused 26.*

## Real providers

AEGIS worked with Groq, OpenRouter and Gemini. This small check sent one call at a time, so it says nothing about heavy traffic ([PROVIDERS.md](docs/PROVIDERS.md)).

- **2 of 45 calls through AEGIS got no answer** and ended after about 19 s. The cause is not proven.
- **The token estimate can be too low:** real input was 1.46 to 1.73 times the estimate for tool traffic on two of the three, and about 3.8 times for long numbers on all three.
- **Models that think can return an empty answer** if the answer limit is small.

## Known limits

- No streaming. Requests that ask for it are refused, and answers arrive in one piece.
- One process, one provider, and just `POST /v1/chat/completions`. A restart forgets all budgets.
- Labels are trusted. Any app can call itself live chat.
- An agent can pass its token budget (see above), and AEGIS knows no daily limits.
- One call may take 60 s at most (a setting). Requests that need more tokens than can be saved up are refused.
- The limit on repeats needs apps that mark them, as the OpenAI SDK does.
- AEGIS has a circuit breaker, which pauses calls to a failing provider. It is off by default, because live chat was slower with it in the tests, but without it a failing provider gets many more calls ([why](results/COMPARISON.md#7-the-circuit-breaker-off-by-default)).
- It listens on your own computer alone, and the status page has no password.

The full list is in [DESIGN.md](docs/DESIGN.md#8-known-limits).

## Tests, measurements and files

`go test ./...` runs the tests. GitHub does the same on Linux after every push. `go run ./cmd/compare tables` prints the comparison's tables from the saved runs.

To repeat the measurement you need Windows, mains power, about an hour, and a copy of the project without `results/comparison`. Build with `go build -o bin/ ./cmd/...`. Then `bin\compare.exe list` shows the 22 runs, and `bin\compare.exe run <name>` makes one.

| Folder | What is in it |
|---|---|
| `cmd/` | The programs: AEGIS, the demo, the simulated provider and the test tools |
| `internal/` | The parts of AEGIS |
| `scenarios/` | The test traffic and settings files |
| `results/` | Reports and saved runs, also [before AEGIS had any controls](results/BASELINE.md) |
| `docs/` | Design, targets, evidence and real providers |

AEGIS is under the [MIT License](LICENSE).
