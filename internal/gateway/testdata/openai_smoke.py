import sys

import openai

base_url, key = sys.argv[1:]
with openai.OpenAI(base_url=base_url, api_key=key, max_retries=0, timeout=5) as client:
    assert [model.id for model in client.models.list()] == ["free/auto", "groq/alpha"]
    request = {"model": "free/auto", "messages": [{"role": "user", "content": "hello"}]}
    response = client.chat.completions.with_raw_response.create(**request)
    assert response.headers["x-para-route"] == "groq/alpha"
    assert response.parse().choices[0].message.content == "mock response"

    with client.chat.completions.create(**request, stream=True, stream_options={"include_usage": True}) as stream:
        chunks = list(stream)
    assert chunks[0].choices[0].delta.content == "mock response"
    assert chunks[1].choices[0].finish_reason == "stop"
    assert chunks[-1].usage.total_tokens == 5

    request["messages"][0]["content"] = "truncate"
    try:
        with client.chat.completions.create(**request, stream=True) as stream:
            assert next(stream).choices[0].delta.content == "mock response"
            list(stream)
    except openai.APIError as err:
        assert "Upstream stream interrupted" in str(err)
    else:
        raise AssertionError("truncated stream did not raise an SDK error")
print(f"openai-python {openai.__version__}: models, chat, SSE usage, truncated SSE error")
