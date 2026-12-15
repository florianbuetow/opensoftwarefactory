FROM golang:1.26-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /function-runner .

FROM golang:1.26-alpine
COPY --from=build /function-runner /usr/local/bin/function-runner
USER 1000:1000
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/function-runner"]
CMD ["-config", "/config/config.yaml"]
