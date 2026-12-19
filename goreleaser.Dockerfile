# Used by GoReleaser (dockers_v2): the binaries are already built for each
# platform and placed in the build context under $TARGETPLATFORM/.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
ARG TARGETPLATFORM
COPY $TARGETPLATFORM/kube-rightsizer /usr/local/bin/kube-rightsizer
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/kube-rightsizer"]
