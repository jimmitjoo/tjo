FROM golang:1.26
ARG CLAUDE_CODE_VERSION=2.1.353
RUN apt-get update && apt-get install -y --no-install-recommends nodejs npm sqlite3 ca-certificates && rm -rf /var/lib/apt/lists/*
RUN npm install -g @anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}
RUN useradd -m -u 1000 agent
USER agent
ENV GOTOOLCHAIN=local
