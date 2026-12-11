// The SDK's service, driven over an in-process gRPC channel the way the
// worker drives a sidecar.
#include <grpcpp/grpcpp.h>
#include <gtest/gtest.h>

#include <atomic>
#include <thread>

#include "service.h"

namespace pb = ::turgon::connector::v1;
using turgon::Json;

namespace {

class Echo final : public turgon::Endpoint {
 public:
  Json Commit(const std::string& op, const std::string& key, const Json& payload) override {
    if (op == "reject") throw turgon::Rejected("the customer is blocked");
    if (op == "boom") throw std::runtime_error("connection reset");
    if (op == "typed") return {{"n", payload.at("n").get<int>()}};  // json::type_error on a string
    if (op == "parse") return {{"n", std::stoi(payload.value("n", std::string("x")))}};
    return {{"op", op}, {"key", key}, {"payload", payload}};
  }
  Json Read(const std::string&, const std::string& id) override {
    if (id == "missing") throw turgon::NotFound("no record");
    return {{"id", id}};
  }
  std::set<std::string> Streams() const override { return {"Pushed"}; }

  class Sub final : public turgon::Subscription {
   public:
    explicit Sub(std::thread t) : t_(std::move(t)) {}
    ~Sub() override {
      if (t_.joinable()) t_.join();
    }

   private:
    std::thread t_;
  };
  std::atomic<int> delivered{0};
  std::unique_ptr<turgon::Subscription> Stream(const std::string& event, const std::string& resume,
                                               turgon::StreamSink& sink) override {
    // Two batches, each delivered only once the worker stored the previous.
    return std::make_unique<Sub>(std::thread([this, event, resume, &sink] {
      for (int i = 1; i <= 2; ++i) {
        sink.Deliver({{"ev-" + std::to_string(i), i, event, {{"resume", resume}}, false}}, "r" + std::to_string(i));
        ++delivered;
      }
    }));
  }
};

class TestConnector final : public turgon::Connector {
 public:
  std::string Name() const override { return "echo"; }
  std::string Version() const override { return "1.2.3"; }
  std::set<std::string> Capabilities() const override { return {"read", "stream"}; }
  std::unique_ptr<turgon::Endpoint> Bind(const turgon::EndpointConfig& cfg) override {
    if (cfg.config.value("bad", false)) throw turgon::Invalid("config.bad");
    last = cfg;
    auto e = std::make_unique<Echo>();
    endpoint = e.get();
    return e;
  }
  turgon::EndpointConfig last;
  Echo* endpoint = nullptr;
};

class SdkTest : public ::testing::Test {
 protected:
  void Start(const std::string& token) {
    service_ = std::make_unique<turgon::Service>(conn_, token, std::chrono::seconds(5));
    grpc::ServerBuilder b;
    b.RegisterService(service_.get());
    server_ = b.BuildAndStart();
    stub_ = pb::Connector::NewStub(server_->InProcessChannel(grpc::ChannelArguments()));
  }
  void TearDown() override {
    if (server_) server_->Shutdown();
  }
  std::unique_ptr<grpc::ClientContext> Ctx(const std::string& token = "") {
    auto c = std::make_unique<grpc::ClientContext>();
    if (!token.empty()) c->AddMetadata("authorization", "Bearer " + token);
    return c;
  }
  grpc::Status Configure(const std::string& instance, const std::string& spec) {
    pb::ConfigureRequest req;
    req.set_instance(instance);
    req.set_endpoint("ep");
    req.set_spec(spec);
    req.set_secret("s3cret");
    (*req.mutable_secrets())["openbao://x"] = "y";
    pb::ConfigureResponse resp;
    return stub_->Configure(Ctx().get(), req, &resp);
  }
  grpc::Status Commit(const std::string& op, const std::string& key, const std::string& payload, std::string* result = nullptr) {
    pb::WriteRequest req;
    req.set_instance("i1");
    req.set_operation(op);
    req.set_idempotency_key(key);
    req.set_payload(payload);
    pb::WriteResponse resp;
    auto st = stub_->Commit(Ctx().get(), req, &resp);
    if (result) *result = resp.result();
    return st;
  }

  TestConnector conn_;
  std::unique_ptr<turgon::Service> service_;
  std::unique_ptr<grpc::Server> server_;
  std::unique_ptr<pb::Connector::Stub> stub_;
};

TEST_F(SdkTest, DescribeConfigureAndWrite) {
  Start("");
  pb::DescribeResponse d;
  ASSERT_TRUE(stub_->Describe(Ctx().get(), pb::DescribeRequest(), &d).ok());
  EXPECT_EQ(d.connector(), "echo");
  EXPECT_EQ(d.version(), "1.2.3");
  EXPECT_EQ(d.protocol(), pb::PROTOCOL_V1);

  EXPECT_EQ(Configure("i1", R"({"name":"other"})").error_code(), grpc::StatusCode::INVALID_ARGUMENT);
  EXPECT_EQ(Configure("i1", R"({"name":"echo","config":{"bad":true}})").error_code(), grpc::StatusCode::INVALID_ARGUMENT);
  ASSERT_TRUE(Configure("i1", R"({"name":"echo","version":"1.2.3","config":{"x":1}})").ok());
  EXPECT_EQ(conn_.last.secret, "s3cret");
  EXPECT_EQ(conn_.last.secrets.at("openbao://x"), "y");
  EXPECT_EQ(conn_.last.config["x"], 1);

  std::string result;
  ASSERT_TRUE(Commit("create", "K1", R"({"amount": 1234567890123.45})", &result).ok());
  Json r = Json::parse(result);
  EXPECT_EQ(r["key"], "K1");
  EXPECT_EQ(r["payload"]["amount"].dump(), "1234567890123.45");

  EXPECT_EQ(Commit("create", "", "{}").error_code(), grpc::StatusCode::INVALID_ARGUMENT);
  EXPECT_EQ(Commit("reject", "K2", "{}").error_code(), grpc::StatusCode::FAILED_PRECONDITION);
  EXPECT_EQ(Commit("boom", "K3", "{}").error_code(), grpc::StatusCode::UNAVAILABLE);
  EXPECT_EQ(Commit("create", "K4", "{not json").error_code(), grpc::StatusCode::INVALID_ARGUMENT);
  // A payload the connector cannot read fails the same way every time: not retried.
  EXPECT_EQ(Commit("typed", "K6", R"({"n":"seven"})").error_code(), grpc::StatusCode::INVALID_ARGUMENT);
  EXPECT_EQ(Commit("parse", "K7", R"({"n":"x"})").error_code(), grpc::StatusCode::INVALID_ARGUMENT);

  pb::ReadRequest rr;
  rr.set_instance("i1");
  rr.set_id("missing");
  pb::ReadResponse rp;
  EXPECT_EQ(stub_->Read(Ctx().get(), rr, &rp).error_code(), grpc::StatusCode::NOT_FOUND);
  // Simulate is not implemented by Echo.
  pb::WriteRequest sim;
  sim.set_instance("i1");
  pb::WriteResponse sr;
  EXPECT_EQ(stub_->Simulate(Ctx().get(), sim, &sr).error_code(), grpc::StatusCode::UNIMPLEMENTED);

  // Released (or never configured, after a restart): ABORTED, and the worker configures again.
  pb::InstanceRequest rel;
  rel.set_instance("i1");
  pb::ReleaseResponse rl;
  ASSERT_TRUE(stub_->Release(Ctx().get(), rel, &rl).ok());
  EXPECT_EQ(Commit("create", "K5", "{}").error_code(), grpc::StatusCode::ABORTED);
  EXPECT_EQ(service_->Instances(), 0u);
}

TEST_F(SdkTest, NumbersADoubleCannotKeepAreRefused) {
  // 15 significant digits survive a double exactly, as written.
  EXPECT_EQ(turgon::ParseJson("12345678901234.6", "x").dump(), "12345678901234.6");
  EXPECT_THROW(turgon::ParseJson("123456789012345.6", "x"), turgon::Invalid);
  // 16 significant digits: refused rather than rounded.
  EXPECT_THROW(turgon::ParseJson(R"({"a": 1234567890123456.7})", "the payload"), turgon::Invalid);
  // Trailing zeros of a fraction and leading zeros carry no precision.
  EXPECT_NO_THROW(turgon::ParseJson(R"({"a": 0.000012345678901234500})", "x"));
  EXPECT_NO_THROW(turgon::ParseJson(R"({"a": 12345678901234.5})", "x"));
  // Integers stay exact as 64-bit integers.
  EXPECT_EQ(turgon::ParseJson("9007199254740993", "x").get<int64_t>(), 9007199254740993LL);
  try {
    turgon::ParseJson(R"({"a": 1234567890123456.7})", "the payload");
  } catch (const turgon::Invalid& e) {
    EXPECT_NE(std::string(e.what()).find("send it as a string"), std::string::npos);
  }
}

TEST_F(SdkTest, TokenIsRequired) {
  Start("tok");
  pb::DescribeResponse d;
  EXPECT_EQ(stub_->Describe(Ctx().get(), pb::DescribeRequest(), &d).error_code(), grpc::StatusCode::UNAUTHENTICATED);
  EXPECT_EQ(stub_->Describe(Ctx("wrong").get(), pb::DescribeRequest(), &d).error_code(), grpc::StatusCode::UNAUTHENTICATED);
  EXPECT_TRUE(stub_->Describe(Ctx("tok").get(), pb::DescribeRequest(), &d).ok());
}

TEST_F(SdkTest, StreamDeliversOnlyWhatTheWorkerAcknowledged) {
  Start("");
  ASSERT_TRUE(Configure("i1", R"({"name":"echo"})").ok());
  auto ctx = Ctx();
  auto stream = stub_->Stream(ctx.get());
  pb::StreamRequest open;
  open.mutable_open()->set_instance("i1");
  open.mutable_open()->set_event("Pushed");
  open.mutable_open()->set_resume("r0");
  ASSERT_TRUE(stream->Write(open));
  pb::StreamBatch b;
  ASSERT_TRUE(stream->Read(&b));
  EXPECT_EQ(b.batch(), 1u);
  EXPECT_EQ(b.resume(), "r1");
  EXPECT_EQ(b.events(0).id(), "ev-1");
  // The connector waits for the acknowledgement before the next batch.
  std::this_thread::sleep_for(std::chrono::milliseconds(100));
  EXPECT_EQ(conn_.endpoint->delivered.load(), 0);
  pb::StreamRequest ack;
  ack.mutable_ack()->set_batch(1);
  ASSERT_TRUE(stream->Write(ack));
  ASSERT_TRUE(stream->Read(&b));
  EXPECT_EQ(b.batch(), 2u);
  ack.mutable_ack()->set_batch(2);
  ASSERT_TRUE(stream->Write(ack));
  ASSERT_TRUE(stream->WritesDone());
  EXPECT_TRUE(stream->Finish().ok());
  EXPECT_EQ(conn_.endpoint->delivered.load(), 2);

  // Opening an event that is not streamed is refused.
  auto ctx2 = Ctx();
  auto s2 = stub_->Stream(ctx2.get());
  open.mutable_open()->set_event("Other");
  s2->Write(open);
  s2->WritesDone();
  EXPECT_EQ(s2->Finish().error_code(), grpc::StatusCode::INVALID_ARGUMENT);
}

}  // namespace
