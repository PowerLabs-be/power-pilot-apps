# The app, built from the root of this repository:
#   docker build -f images/app.Dockerfile --build-arg VERSION=1.0.0 .
# Tests bring their own keys with --build-context trust=<folder>
FROM scratch AS trust
COPY trust/ /

FROM --platform=$BUILDPLATFORM golang:1.26.12@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3 AS build
WORKDIR /src
COPY src/go.mod src/go.sum ./
RUN go mod download
COPY src/ ./
COPY --from=trust /operators /servers /trust/
# Stops here while nobody can log in or there is no service to call
RUN go run ./internal/trust/check /trust
RUN ./licenses.sh >/licenses.txt
ARG VERSION
ARG TARGETARCH
RUN CGO_ENABLED=0 GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=${VERSION:?}" -o /lifeline-app ./cmd/lifeline-app

FROM scratch
ARG VERSION
LABEL io.hass.type="app" io.hass.version="$VERSION" \
  org.opencontainers.image.source="https://github.com/PowerLabs-be/power-pilot-apps"
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /licenses.txt /
COPY --from=build /trust /trust
COPY --from=build /lifeline-app /
ENTRYPOINT ["/lifeline-app"]
