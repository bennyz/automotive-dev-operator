ARG BUILDPLATFORM
# The cache is the same for every architecture, so opm makes it on the build
# machine's own: another architecture's opm would need emulation.
FROM --platform=$BUILDPLATFORM quay.io/operator-framework/opm:latest AS cache

ADD catalog /configs
RUN ["/bin/opm", "serve", "/configs", "--cache-dir=/tmp/cache", "--cache-only"]

FROM quay.io/operator-framework/opm:latest

ENTRYPOINT ["/bin/opm"]
CMD ["serve", "/configs", "--cache-dir=/tmp/cache"]

COPY --from=cache /configs /configs
COPY --from=cache /tmp/cache /tmp/cache

LABEL operators.operatorframework.io.index.configs.v1=/configs
