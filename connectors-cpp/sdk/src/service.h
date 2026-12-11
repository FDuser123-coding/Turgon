// The gRPC service behind turgon::Serve; internal to the SDK.
#pragma once

#include <grpcpp/grpcpp.h>

#include <chrono>
#include <map>
#include <memory>
#include <mutex>
#include <string>

#include "turgon/connector.h"
#include "turgon/connector/v1/connector.grpc.pb.h"

namespace turgon {

// The instance is not configured (the sidecar restarted): ABORTED.
struct Aborted : ConnectorError {
  using ConnectorError::ConnectorError;
};

// Maps an exception to the status the protocol defines for it.
grpc::Status ToStatus(const std::exception_ptr& ex);

class Service final : public ::turgon::connector::v1::Connector::Service {
 public:
  Service(Connector& connector, std::string token, std::chrono::seconds ack_timeout);

  // The number of configured instances.
  size_t Instances();

  using Ctx = grpc::ServerContext;
  grpc::Status Describe(Ctx*, const ::turgon::connector::v1::DescribeRequest*, ::turgon::connector::v1::DescribeResponse*) override;
  grpc::Status Configure(Ctx*, const ::turgon::connector::v1::ConfigureRequest*, ::turgon::connector::v1::ConfigureResponse*) override;
  grpc::Status Release(Ctx*, const ::turgon::connector::v1::InstanceRequest*, ::turgon::connector::v1::ReleaseResponse*) override;
  grpc::Status Check(Ctx*, const ::turgon::connector::v1::InstanceRequest*, ::turgon::connector::v1::CheckResponse*) override;
  grpc::Status Simulate(Ctx*, const ::turgon::connector::v1::WriteRequest*, ::turgon::connector::v1::WriteResponse*) override;
  grpc::Status Commit(Ctx*, const ::turgon::connector::v1::WriteRequest*, ::turgon::connector::v1::WriteResponse*) override;
  grpc::Status Confirm(Ctx*, const ::turgon::connector::v1::ConfirmRequest*, ::turgon::connector::v1::ConfirmResponse*) override;
  grpc::Status Read(Ctx*, const ::turgon::connector::v1::ReadRequest*, ::turgon::connector::v1::ReadResponse*) override;
  grpc::Status Poll(Ctx*, const ::turgon::connector::v1::PollRequest*, ::turgon::connector::v1::PollResponse*) override;
  grpc::Status Discover(Ctx*, const ::turgon::connector::v1::DiscoverRequest*, ::turgon::connector::v1::DiscoverResponse*) override;
  grpc::Status Receive(Ctx*, const ::turgon::connector::v1::ReceiveRequest*, ::turgon::connector::v1::ReceiveResponse*) override;
  grpc::Status Export(Ctx*, const ::turgon::connector::v1::ExportRequest*, grpc::ServerWriter<::turgon::connector::v1::ExportRecord>*) override;
  grpc::Status Stream(Ctx*, grpc::ServerReaderWriter<::turgon::connector::v1::StreamBatch, ::turgon::connector::v1::StreamRequest>*) override;

 private:
  grpc::Status Authorize(Ctx* ctx) const;
  std::shared_ptr<Endpoint> Instance(const std::string& id);
  template <typename F>
  grpc::Status Answer(Ctx* ctx, F&& f);

  Connector& connector_;
  const std::string token_;
  const std::chrono::seconds ack_timeout_;
  std::mutex mu_;
  std::map<std::string, std::shared_ptr<Endpoint>> instances_;
};

}  // namespace turgon
