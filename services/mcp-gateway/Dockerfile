FROM golang:1.26-alpine AS build

WORKDIR /src
RUN apk add --no-cache ca-certificates
COPY go.mod ./
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /mcp-gateway .

# Alpine provides a process environment for stdio MCP programs. The image carries three MCP
# servers, each registered as a service on the MCP Gateway page by its command:
# duckduckgo-mcp-server (web search without an account), and the official reference servers
# mcp-server-fetch and mcp-server-sequential-thinking.
FROM alpine:3.22
RUN apk add --no-cache python3 py3-pip nodejs npm \
    && pip install --no-cache-dir --break-system-packages duckduckgo-mcp-server mcp-server-fetch==2026.11.27 \
    && npm install --global --omit=dev @modelcontextprotocol/server-sequential-thinking@2.2.0 \
    && npm cache clean --force
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /mcp-gateway /mcp-gateway
USER 1000:1000
EXPOSE 8080
ENTRYPOINT ["/mcp-gateway"]
