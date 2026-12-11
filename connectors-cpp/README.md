# C++ connector SDK

Write a Turgon connector in C++: it serves the connector protocol
(`proto/turgon/connector/v1/connector.proto`) as a sidecar next to the worker, the
way the Camel/Java connectors do. The worker keeps everything that governs a write
(policy, approvals, idempotency records, rate limits, the circuit breaker, audit);
the connector only talks to its system. Useful where the system's client library is
C or C++ (a vendor SDK, a mainframe gateway, an embedded database).

```cpp
#include "turgon/connector.h"

class Orders final : public turgon::Endpoint {
 public:
  turgon::Json Commit(const std::string& op, const std::string& key, const turgon::Json& payload) override {
    // Look the key up in the system first: a retried write carries the same key.
    ...
  }
};

class MyConnector final : public turgon::Connector {
 public:
  std::string Name() const override { return "my-system"; }
  std::string Version() const override { return "1.0.0"; }
  std::set<std::string> Capabilities() const override { return {"read", "poll"}; }
  std::unique_ptr<turgon::Endpoint> Bind(const turgon::EndpointConfig& cfg) override { ... }
};

int main() {
  MyConnector c;
  turgon::Serve(c, turgon::OptionsFromEnv(c));
}
```

- **Errors** are exceptions: `turgon::Invalid` (the payload is not valid for the
  system), `Rejected` (a business rule refused the write), `NotFound`, `Unsupported`,
  `Unauthenticated` (a webhook's signature). Anything else is transient and the
  worker retries. Messages reach operators: name fields, never values.
- **Instances**: the worker configures an endpoint per instance; after a sidecar
  restart an unknown instance answers ABORTED and the worker configures it again.
- **Numbers**: payload numbers with a fraction are doubles. A number with more than
  15 significant digits is refused (`Invalid`) rather than rounded: send such
  amounts as strings.
- **Streams**: `Endpoint::Stream` hands batches to `StreamSink::Deliver`, which
  returns only once the worker stored them; confirm to the system only then.
- **Serving**: `TURGON_CONNECTOR_LISTEN` (default
  `unix:///var/run/turgon/connectors/<name>.sock`) and `TURGON_CONNECTOR_TOKEN` (a
  bearer token, required on TCP), as for the Java sidecars; the worker names the
  sidecar in `TURGON_CONNECTORS`. Its manifest says `runtime: cpp`.

`file-ledger/` is the reference connector: records appended to a JSON-lines ledger
a legacy batch job reads, idempotent by key, read back by line, polled as events
(`examples/connectors/file-ledger.yaml`).

```sh
sudo apt-get install libgrpc++-dev protobuf-compiler-grpc nlohmann-json3-dev libgtest-dev libssl-dev
cmake -S connectors-cpp -B connectors-cpp/build -G Ninja && cmake --build connectors-cpp/build
ctest --test-dir connectors-cpp/build
TURGON_TEST_CONNECTOR_FILE_LEDGER=$PWD/connectors-cpp/build/turgon-connector-file-ledger \
  go test ./pkg/connector/remote -run TestCppSidecar
```
