# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

FROM golang:1.26.12-alpine@sha256:d34389256c71ba781b9caf896befc399bc5327885fe91de8d3edf449a6c04b2c AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /provider ./e2e/fixtures/sg08-provider
FROM scratch
COPY --from=build /provider /provider
USER 1000:1000
ENTRYPOINT ["/provider"]