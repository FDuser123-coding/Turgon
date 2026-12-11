// The connector protocol's server side: requests name an instance the
// worker configured; an unknown one (the sidecar restarted) answers
// ABORTED, and the worker configures it again.
#include "service.h"

#include <openssl/crypto.h>

#include <algorithm>
#include <cctype>
#include <chrono>
#include <condition_variable>
#include <cstring>
#include <iostream>
#include <mutex>

namespace turgon {

namespace pb = ::turgon::connector::v1;
using grpc::ServerContext;
using grpc::Status;
using grpc::StatusCode;

namespace {

// A SAX handler that builds the DOM and refuses numbers a double cannot keep.
class StrictSax : public nlohmann::detail::json_sax_dom_parser<Json> {
 public:
  explicit StrictSax(Json& j) : json_sax_dom_parser(j, false) {}
  std::string too_precise;

  bool number_float(Json::number_float_t val, const std::string& lexeme) {
    int digits = 0;
    bool leading = true;
    for (char c : lexeme) {
      if (c == 'e' || c == 'E') break;
      if (!std::isdigit(static_cast<unsigned char>(c))) continue;
      if (leading && c == '0') continue;
      leading = false;
      ++digits;
    }
    // Trailing zeros of a fraction carry no precision: 1.50 is 1.5.
    if (lexeme.find('.') != std::string::npos && lexeme.find_first_of("eE") == std::string::npos) {
      for (auto it = lexeme.rbegin(); it != lexeme.rend() && *it == '0' && digits > 0; ++it) --digits;
    }
    if (digits > 15) {
      too_precise = lexeme;
      return false;
    }
    return json_sax_dom_parser::number_float(val, lexeme);
  }
};

std::string Bytes(const Json& j) { return j.is_null() ? std::string() : j.dump(); }

pb::Event ToProto(const Event& e, bool with_position) {
  pb::Event out;
  out.set_id(e.id);
  if (with_position) out.set_position(e.position);
  out.set_name(e.name);
  out.set_payload(Bytes(e.payload));
  out.set_skip(e.skip);
  return out;
}

}  // namespace

Json ParseJson(const std::string& text, const std::string& what) {
  if (text.empty()) return Json();
  Json j;
  StrictSax sax(j);
  bool ok = false;
  try {
    ok = Json::sax_parse(text, &sax, nlohmann::detail::input_format_t::json, false);
  } catch (const Json::exception&) {
    ok = false;
  }
  if (!sax.too_precise.empty()) {
    throw Invalid(what + " has a number with more significant digits than a double keeps (15): send it as a string");
  }
  if (!ok || sax.is_errored()) throw Invalid(what + " is not JSON");
  return j;
}

Status ToStatus(const std::exception_ptr& ex) {
  try {
    std::rethrow_exception(ex);
  } catch (const Invalid& e) {
    return Status(StatusCode::INVALID_ARGUMENT, e.what());
  } catch (const Rejected& e) {
    return Status(StatusCode::FAILED_PRECONDITION, e.what());
  } catch (const NotFound& e) {
    return Status(StatusCode::NOT_FOUND, e.what());
  } catch (const Unsupported& e) {
    return Status(StatusCode::UNIMPLEMENTED, e.what());
  } catch (const Unauthenticated& e) {
    return Status(StatusCode::PERMISSION_DENIED, e.what());
  } catch (const Aborted& e) {
    return Status(StatusCode::ABORTED, e.what());
  } catch (const Json::exception& e) {
    // A payload field of the wrong type or missing: the same every time.
    return Status(StatusCode::INVALID_ARGUMENT, e.what());
  } catch (const std::invalid_argument& e) {
    // std::stoi and friends on a value that does not parse.
    return Status(StatusCode::INVALID_ARGUMENT, e.what());
  } catch (const std::out_of_range& e) {
    return Status(StatusCode::INVALID_ARGUMENT, e.what());
  } catch (const std::exception& e) {
    // The network or the system (throttled, down): the worker retries.
    std::cerr << "turgon connector: call failed, the worker retries: " << e.what() << std::endl;
    return Status(StatusCode::UNAVAILABLE, e.what());
  } catch (...) {
    return Status(StatusCode::UNAVAILABLE, "unknown failure");
  }
}

Service::Service(Connector& connector, std::string token, std::chrono::seconds ack_timeout)
    : connector_(connector), token_(std::move(token)), ack_timeout_(ack_timeout) {}

Status Service::Authorize(ServerContext* ctx) const {
  if (token_.empty()) return Status::OK;
  const std::string want = "Bearer " + token_;
  auto it = ctx->client_metadata().find("authorization");
  if (it == ctx->client_metadata().end() || it->second.size() != want.size() ||
      CRYPTO_memcmp(it->second.data(), want.data(), want.size()) != 0) {
    return Status(StatusCode::UNAUTHENTICATED, "a bearer token is required");
  }
  return Status::OK;
}

std::shared_ptr<Endpoint> Service::Instance(const std::string& id) {
  std::lock_guard<std::mutex> lock(mu_);
  auto it = instances_.find(id);
  if (it == instances_.end()) throw Aborted("instance " + id + " is not configured");
  return it->second;
}

size_t Service::Instances() {
  std::lock_guard<std::mutex> lock(mu_);
  return instances_.size();
}

template <typename F>
Status Service::Answer(ServerContext* ctx, F&& f) {
  Status auth = Authorize(ctx);
  if (!auth.ok()) return auth;
  try {
    f();
    return Status::OK;
  } catch (...) {
    return ToStatus(std::current_exception());
  }
}

Status Service::Describe(ServerContext* ctx, const pb::DescribeRequest*, pb::DescribeResponse* out) {
  return Answer(ctx, [&] {
    out->set_protocol(pb::PROTOCOL_V1);
    out->set_connector(connector_.Name());
    out->set_version(connector_.Version());
    for (const auto& c : connector_.Capabilities()) out->add_capabilities(c);
  });
}

Status Service::Configure(ServerContext* ctx, const pb::ConfigureRequest* req, pb::ConfigureResponse* out) {
  return Answer(ctx, [&] {
    if (req->instance().empty()) throw Invalid("the instance has no ID");
    Json spec = ParseJson(req->spec(), "the spec");
    std::string name = spec.is_object() ? spec.value("name", "") : "";
    if (name != connector_.Name()) {
      throw Invalid("the spec is for connector " + name + ", this is " + connector_.Name());
    }
    EndpointConfig cfg;
    cfg.endpoint = req->endpoint();
    cfg.connector = name;
    cfg.version = spec.value("version", "");
    cfg.config = spec.contains("config") && !spec["config"].is_null() ? spec["config"] : Json::object();
    cfg.secret = req->secret();
    cfg.secrets.insert(req->secrets().begin(), req->secrets().end());
    std::shared_ptr<Endpoint> e = connector_.Bind(cfg);
    {
      std::lock_guard<std::mutex> lock(mu_);
      // A replaced endpoint is destroyed once calls in flight let go of it.
      instances_[req->instance()] = e;
    }
    for (const auto& s : e->Streams()) out->add_streamed_events(s);
    for (const auto& w : e->Webhooks()) out->add_webhook_events(w);
    for (const auto& [ev, why] : e->WebhookErrors()) (*out->mutable_webhook_errors())[ev] = why;
    std::cerr << "turgon connector: configured " << cfg.endpoint << " as " << req->instance() << std::endl;
  });
}

Status Service::Release(ServerContext* ctx, const pb::InstanceRequest* req, pb::ReleaseResponse*) {
  return Answer(ctx, [&] {
    std::lock_guard<std::mutex> lock(mu_);
    instances_.erase(req->instance());
  });
}

Status Service::Check(ServerContext* ctx, const pb::InstanceRequest* req, pb::CheckResponse* out) {
  return Answer(ctx, [&] {
    for (const auto& r : Instance(req->instance())->Check()) {
      auto* c = out->add_results();
      c->set_name(r.name);
      c->set_ok(r.ok);
      c->set_detail(r.detail);
      c->set_fix(r.fix);
    }
  });
}

Status Service::Simulate(ServerContext* ctx, const pb::WriteRequest* req, pb::WriteResponse* out) {
  return Answer(ctx, [&] {
    auto e = Instance(req->instance());
    out->set_result(Bytes(e->Simulate(req->operation(), ParseJson(req->payload(), "the payload"))));
  });
}

Status Service::Commit(ServerContext* ctx, const pb::WriteRequest* req, pb::WriteResponse* out) {
  return Answer(ctx, [&] {
    if (req->idempotency_key().empty()) throw Invalid("the write has no idempotency key");
    auto e = Instance(req->instance());
    out->set_result(Bytes(e->Commit(req->operation(), req->idempotency_key(), ParseJson(req->payload(), "the payload"))));
  });
}

Status Service::Confirm(ServerContext* ctx, const pb::ConfirmRequest* req, pb::ConfirmResponse*) {
  return Answer(ctx, [&] {
    auto e = Instance(req->instance());
    e->Confirm(req->operation(), ParseJson(req->result(), "the result"));
  });
}

Status Service::Read(ServerContext* ctx, const pb::ReadRequest* req, pb::ReadResponse* out) {
  return Answer(ctx, [&] {
    out->set_record(Bytes(Instance(req->instance())->Read(req->operation(), req->id())));
  });
}

Status Service::Poll(ServerContext* ctx, const pb::PollRequest* req, pb::PollResponse* out) {
  return Answer(ctx, [&] {
    for (const auto& e : Instance(req->instance())->Poll(req->event(), req->after(), req->limit())) {
      *out->add_events() = ToProto(e, true);
    }
  });
}

Status Service::Discover(ServerContext* ctx, const pb::DiscoverRequest* req, pb::DiscoverResponse* out) {
  return Answer(ctx, [&] {
    std::vector<std::string> objects(req->objects().begin(), req->objects().end());
    out->set_catalog(Bytes(Instance(req->instance())->Discover(objects)));
  });
}

Status Service::Receive(ServerContext* ctx, const pb::ReceiveRequest* req, pb::ReceiveResponse* out) {
  return Answer(ctx, [&] {
    auto e = Instance(req->instance());
    if (!e->Webhooks().count(req->event())) {
      throw Invalid("event " + req->event() + " is not configured to arrive by webhook");
    }
    std::map<std::string, std::vector<std::string>> headers;
    for (const auto& [k, v] : req->headers()) {
      std::string key = k;
      std::transform(key.begin(), key.end(), key.begin(), [](unsigned char c) { return std::tolower(c); });
      auto& vals = headers[key];
      vals.insert(vals.end(), v.values().begin(), v.values().end());
    }
    for (const auto& ev : e->Receive(req->event(), headers, req->body(), req->received_unix_millis())) {
      *out->add_events() = ToProto(ev, false);
    }
  });
}

Status Service::Export(ServerContext* ctx, const pb::ExportRequest* req, grpc::ServerWriter<pb::ExportRecord>* out) {
  return Answer(ctx, [&] {
    Instance(req->instance())->Export(req->name(), [&](const std::map<std::string, std::string>& fields) {
      if (ctx->IsCancelled()) return false;
      pb::ExportRecord rec;
      rec.mutable_fields()->insert(fields.begin(), fields.end());
      return out->Write(rec);
    });
    if (ctx->IsCancelled()) throw std::runtime_error("the worker stopped reading");
  });
}

namespace {

// Batches waiting for the worker's acknowledgement, on one stream.
class Sink : public StreamSink {
 public:
  Sink(grpc::ServerReaderWriter<pb::StreamBatch, pb::StreamRequest>* stream, std::chrono::seconds timeout)
      : stream_(stream), timeout_(timeout) {}

  void Deliver(const std::vector<Event>& events, const std::string& resume) override {
    std::unique_lock<std::mutex> lock(mu_);
    if (closed_) throw std::runtime_error("the worker's stream is closed");
    uint64_t id = ++next_;
    pb::StreamBatch b;
    b.set_batch(id);
    b.set_resume(resume);
    for (const auto& e : events) *b.add_events() = ToProto(e, true);
    pending_.insert(id);
    {
      std::lock_guard<std::mutex> write(write_mu_);
      if (!stream_->Write(b)) {
        pending_.erase(id);
        throw std::runtime_error("the worker's stream closed before it stored the batch");
      }
    }
    bool acked = cv_.wait_for(lock, timeout_, [&] { return closed_ || !pending_.count(id); });
    bool still = pending_.erase(id) > 0;
    if (!acked || still) {
      throw std::runtime_error(closed_ ? "the worker's stream closed before it stored the batch"
                                       : "the worker did not store the batch in time");
    }
  }

  bool Open() const override {
    std::lock_guard<std::mutex> lock(mu_);
    return !closed_;
  }

  void Ack(uint64_t id) {
    std::lock_guard<std::mutex> lock(mu_);
    pending_.erase(id);
    cv_.notify_all();
  }

  void Close() {
    std::lock_guard<std::mutex> lock(mu_);
    closed_ = true;
    cv_.notify_all();
  }

 private:
  grpc::ServerReaderWriter<pb::StreamBatch, pb::StreamRequest>* stream_;
  std::chrono::seconds timeout_;
  mutable std::mutex mu_;
  std::mutex write_mu_;
  std::condition_variable cv_;
  std::set<uint64_t> pending_;
  uint64_t next_ = 0;
  bool closed_ = false;
};

}  // namespace

Status Service::Stream(ServerContext* ctx, grpc::ServerReaderWriter<pb::StreamBatch, pb::StreamRequest>* stream) {
  Status auth = Authorize(ctx);
  if (!auth.ok()) return auth;
  pb::StreamRequest req;
  if (!stream->Read(&req)) return Status::OK;
  if (!req.has_open()) return Status(StatusCode::INVALID_ARGUMENT, "open the stream first");
  Sink sink(stream, ack_timeout_);
  std::unique_ptr<Subscription> sub;
  try {
    auto e = Instance(req.open().instance());
    if (!e->Streams().count(req.open().event())) {
      throw Invalid("event " + req.open().event() + " does not arrive by stream");
    }
    sub = e->Stream(req.open().event(), req.open().resume(), sink);
  } catch (...) {
    return ToStatus(std::current_exception());
  }
  // Acknowledgements until the worker closes the stream.
  while (stream->Read(&req)) {
    if (req.has_ack()) {
      sink.Ack(req.ack().batch());
    } else if (req.has_open()) {
      sink.Close();
      sub.reset();
      return Status(StatusCode::INVALID_ARGUMENT, "the stream is already open");
    }
  }
  sink.Close();
  sub.reset();
  return Status::OK;
}

}  // namespace turgon
