FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH TARGETVARIANT
RUN if [ "$TARGETOS" != linux ] || [ "$TARGETARCH" != amd64 ] || { [ -n "$TARGETVARIANT" ] && [ "$TARGETVARIANT" != v1 ]; }; then \
      echo "unsupported target platform: ${TARGETOS}/${TARGETARCH}${TARGETVARIANT:+/${TARGETVARIANT}} (supported: linux/amd64)" >&2; \
      exit 1; \
    fi
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /cbuild ./cmd/cbuild

FROM scratch
COPY --from=build /cbuild /cbuild
ENTRYPOINT ["/cbuild"]
