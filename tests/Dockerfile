FROM python:3.14-slim
COPY --from=ghcr.io/astral-sh/uv:latest /uv /bin/uv
RUN uv pip install --system --no-cache homeassistant==2026.12.2
RUN python -c 'import json, pathlib, homeassistant; p=pathlib.Path(homeassistant.__file__).parent / "components/conversation/manifest.json"; print(*json.loads(p.read_text())["requirements"], sep="\n")' > /tmp/conversation.txt \
    && uv pip install --system --no-cache -r /tmp/conversation.txt
WORKDIR /app
COPY custom_components/ custom_components/
COPY tests/test_assist.py test_assist.py
RUN python -m unittest -v test_assist
