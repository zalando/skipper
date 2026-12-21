FROM gcr.io/oss-fuzz-base/base-builder-go@sha256:7df468daf9f925372262eeeeb7cc4f344360638c16a0d441f353e8ab8ed64c94

COPY . $SRC/skipper
COPY ./.clusterfuzzlite/build.sh $SRC/

WORKDIR $SRC/skipper
