# The image ghcr.io/lab86-io/axs. Run scripts/build.sh first; this only copies.
#   docker run --rm -it -v ~/.axs:/root/.axs ghcr.io/lab86-io/axs HOST
#   docker run -d -p 7422:7422/udp -p 7422:7422 -v axs:/root/.axs ghcr.io/lab86-io/axs serve
FROM alpine:3
ARG TARGETARCH
COPY --chmod=755 dist/axs-linux-$TARGETARCH /usr/local/bin/axs
ENTRYPOINT ["axs"]
EXPOSE 7422/udp 7422/tcp
