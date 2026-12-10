ARG TARGETARCH

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

ARG SOURCE_REVISION
ARG TARGETARCH
ARG VERSION

LABEL org.opencontainers.image.source="https://github.com/agoodkind/pr-review-agent"
LABEL org.opencontainers.image.revision="${SOURCE_REVISION}"
LABEL org.opencontainers.image.version="${VERSION}"

COPY dist/pr-review-agent_linux_${TARGETARCH}/pr-review-agent /pr-review-agent
COPY runtime.json /runtime.json
COPY config/ /config/

WORKDIR /

USER 65532:65532

EXPOSE 3000

ENTRYPOINT ["/pr-review-agent"]
