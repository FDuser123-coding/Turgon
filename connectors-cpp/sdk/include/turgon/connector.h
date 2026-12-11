// Turgon's connector SDK for C++: a connector serves Turgon's connector
// protocol (proto/turgon/connector/v1/connector.proto) as a sidecar, like
// the Camel/Java connectors do. The worker keeps everything that governs a
// write (policy, approval, idempotency records, rate limits, the circuit
// breaker, audit); the connector only talks to its system.
//
// Implement Connector (what the connector is, and how it binds an
// endpoint) and Endpoint (what one bound endpoint does), then call Serve.
#pragma once

#include <cstdint>
#include <functional>
#include <map>
#include <memory>
#include <set>
#include <stdexcept>
#include <string>
#include <vector>

#include <nlohmann/json.hpp>

namespace turgon {

// JSON documents: payloads, results, records. Numbers with a fraction are
// doubles: the SDK refuses a payload number with more than 15 significant
// digits (a double keeps no more), so an amount is never rounded silently;
// such values travel as strings.
using Json = nlohmann::json;

// The failures the worker treats differently from transient ones. Their
// messages reach operators: name fields, never their values. Anything else
// thrown is transient, and the worker retries.
struct ConnectorError : std::runtime_error {
  using std::runtime_error::runtime_error;
};
// The payload or ID is not valid for the system.
struct Invalid : ConnectorError {
  using ConnectorError::ConnectorError;
};
// The system refused the write (a business rule).
struct Rejected : ConnectorError {
  using ConnectorError::ConnectorError;
};
// Read: no such record.
struct NotFound : ConnectorError {
  using ConnectorError::ConnectorError;
};
// The endpoint does not do this.
struct Unsupported : ConnectorError {
  using ConnectorError::ConnectorError;
};
// Receive: the webhook's signature is missing, wrong or expired.
struct Unauthenticated : ConnectorError {
  using ConnectorError::ConnectorError;
};

// An endpoint's compiled configuration (the runtime spec's connector entry)
// and its secrets, resolved by the worker from its secret manager.
struct EndpointConfig {
  std::string endpoint;   // the endpoint's name in the spec
  std::string connector;  // the connector's name
  std::string version;    // the connector version the spec was compiled for
  Json config;            // connector-specific; an empty object when none
  std::string secret;     // the value of the endpoint's secretRef
  std::map<std::string, std::string> secrets;  // secretRefs inside config, by reference
};

struct Event {
  // Unique within the source and stable across re-reads.
  std::string id;
  int64_t position = 0;
  std::string name;
  Json payload;
  // A position read past without an event to start (items a filter left
  // out): the worker moves its cursor and starts nothing.
  bool skip = false;
};

struct CheckResult {
  std::string name;
  bool ok = false;
  std::string detail;
  std::string fix;
};

// Where a pushed event's batches go (Endpoint::Stream).
class StreamSink {
 public:
  virtual ~StreamSink() = default;
  // Sends a batch and returns once the worker has stored it: confirm it to
  // the system only then. Throws when the worker's stream closed or did
  // not store the batch in time; fail the system's call then, so it sends
  // the batch again.
  virtual void Deliver(const std::vector<Event>& events, const std::string& resume) = 0;
  virtual bool Open() const = 0;
};

// A subscription to a pushed event; destroying it ends the subscription.
class Subscription {
 public:
  virtual ~Subscription() = default;
};

// One endpoint bound to its system. Only Commit is required; the others
// throw Unsupported unless overridden (declare the matching capability).
// Calls may come from several threads at once.
class Endpoint {
 public:
  virtual ~Endpoint() = default;

  // Dry-runs a write and returns a preview of the resulting document.
  virtual Json Simulate(const std::string& operation, const Json& payload) {
    (void)operation, (void)payload;
    throw Unsupported("simulate");
  }
  // Performs a write. A retried write carries the same idempotency key:
  // look it up in the system (a reference field) before writing again.
  virtual Json Commit(const std::string& operation, const std::string& idempotency_key, const Json& payload) = 0;
  // Reads a committed write back; throws when it is not there.
  virtual void Confirm(const std::string& operation, const Json& result) {
    (void)operation, (void)result;
    throw Unsupported("confirm");
  }
  virtual Json Read(const std::string& operation, const std::string& id) {
    (void)operation, (void)id;
    throw Unsupported("read");
  }
  // Up to limit events named event with position > after, in order.
  virtual std::vector<Event> Poll(const std::string& event, int64_t after, int32_t limit) {
    (void)event, (void)after, (void)limit;
    throw Unsupported("poll");
  }
  // The events the system pushes, delivered by Stream rather than polled.
  virtual std::set<std::string> Streams() const { return {}; }
  virtual std::unique_ptr<Subscription> Stream(const std::string& event, const std::string& resume, StreamSink& sink) {
    (void)event, (void)resume, (void)sink;
    throw Unsupported("stream");
  }
  // The events that may also arrive by webhook (still polled, to reconcile).
  virtual std::set<std::string> Webhooks() const { return {}; }
  // Why an event configured for webhooks cannot arrive by one, by event.
  virtual std::map<std::string, std::string> WebhookErrors() const { return {}; }
  // Verifies one webhook delivery and returns its events (positions are
  // ignored; use Poll's IDs). headers are keyed by lower-case name.
  virtual std::vector<Event> Receive(const std::string& event,
                                     const std::map<std::string, std::vector<std::string>>& headers,
                                     const std::string& body, int64_t received_unix_millis) {
    (void)event, (void)headers, (void)body, (void)received_unix_millis;
    throw Unsupported("webhook");
  }
  // Calls each for every record of a named export; stop when it returns false.
  virtual void Export(const std::string& name, const std::function<bool(const std::map<std::string, std::string>&)>& each) {
    (void)name, (void)each;
    throw Unsupported("export");
  }
  // What the system holds, as {"objects": [...], "uses": [...]} (pkg/meta.Catalog).
  virtual Json Discover(const std::vector<std::string>& objects) {
    (void)objects;
    throw Unsupported("discover");
  }
  virtual std::vector<CheckResult> Check() { throw Unsupported("check"); }
};

// A connector type: it binds endpoints to their systems.
class Connector {
 public:
  virtual ~Connector() = default;
  // The connector manifest's name, such as file-ledger.
  virtual std::string Name() const = 0;
  // Semver; the worker checks the spec was compiled for it.
  virtual std::string Version() const = 0;
  // What endpoints implement beyond Commit: "simulate", "confirm", "read",
  // "poll", "export", "check", "stream", "discover", "webhook".
  virtual std::set<std::string> Capabilities() const = 0;
  // Binds an endpoint. Called again with a new instance when a secret
  // rotates; the old endpoint is destroyed once the worker released it.
  virtual std::unique_ptr<Endpoint> Bind(const EndpointConfig& config) = 0;
};

struct ServeOptions {
  // unix:///path/to.sock, or host:port (which needs a token).
  std::string listen;
  // When set, the worker must send it as a bearer token (constant-time check).
  std::string token;
  // How long a pushed batch waits for the worker to store it.
  int ack_timeout_seconds = 60;
};

// The options from the environment, as the Java sidecars take them:
// TURGON_CONNECTOR_LISTEN (default unix:///var/run/turgon/connectors/<name>.sock)
// and TURGON_CONNECTOR_TOKEN.
ServeOptions OptionsFromEnv(const Connector& connector);

// Serves the connector until the process is signalled (SIGTERM, SIGINT).
// Throws std::invalid_argument for options it refuses (TCP without a token).
void Serve(Connector& connector, const ServeOptions& options);

// Parses JSON the way the SDK does: refusing numbers a double cannot keep.
// Throws Invalid, naming what.
Json ParseJson(const std::string& text, const std::string& what);

}  // namespace turgon
