FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /mailing-label-printer .

FROM scratch
LABEL org.opencontainers.image.source="https://github.com/thommahoney/mailing-label-printer" \
      org.opencontainers.image.description="Finds the mailing label in an image or PDF and prints it on a half-sheet label." \
      org.opencontainers.image.licenses="MIT"
COPY --from=build /mailing-label-printer /mailing-label-printer
COPY LICENSE THIRD_PARTY_NOTICES /
USER 65532:65532
ENTRYPOINT ["/mailing-label-printer"]
