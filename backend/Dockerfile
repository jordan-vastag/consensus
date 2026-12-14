FROM golang:1.25

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

ENV GIN_MODE=release

COPY . .
RUN go build -v -o app .

# Reported as service.version on all telemetry (set to the git SHA in CI).
ARG GIT_SHA=dev
ENV SERVICE_VERSION=$GIT_SHA

CMD ["./app"]
