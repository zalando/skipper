FROM gcr.io/oss-fuzz-base/base-builder-go@sha256:bfce035044bd29dc550fd2a35dce722f6db806404e317bb395799f2ec67a04ed

COPY . $SRC/skipper
COPY ./.clusterfuzzlite/build.sh $SRC/

WORKDIR $SRC/skipper
