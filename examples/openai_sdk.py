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
