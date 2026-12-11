// Serve: listens on a Unix socket (by default) or, with a token, on TCP.
#include <grpcpp/grpcpp.h>
#include <sys/stat.h>
#include <unistd.h>

#include <atomic>
#include <csignal>
#include <cstdlib>
#include <filesystem>
#include <iostream>
#include <thread>

#include "service.h"

namespace turgon {

namespace {

std::string Env(const char* key, const std::string& def) {
  const char* v = std::getenv(key);
  return v && *v ? std::string(v) : def;
}

std::atomic<bool> stopping{false};

void OnSignal(int) { stopping = true; }

}  // namespace

ServeOptions OptionsFromEnv(const Connector& connector) {
  ServeOptions o;
  o.listen = Env("TURGON_CONNECTOR_LISTEN", "unix:///var/run/turgon/connectors/" + connector.Name() + ".sock");
  o.token = Env("TURGON_CONNECTOR_TOKEN", "");
  return o;
}

void Serve(Connector& connector, const ServeOptions& options) {
  const std::string& listen = options.listen;
  std::string sock;
  if (listen.rfind("unix://", 0) == 0) {
    sock = listen.substr(7);
    if (sock.size() > 107) {
      throw std::invalid_argument("the socket path " + sock + " is longer than Unix sockets allow (107 bytes)");
    }
    std::filesystem::create_directories(std::filesystem::path(sock).parent_path());
    std::filesystem::remove(sock);  // left by a previous run
  } else {
    if (listen.find(':') == std::string::npos) {
      throw std::invalid_argument("TURGON_CONNECTOR_LISTEN " + listen + ": want unix:///path or host:port");
    }
    // Whoever reaches the sidecar can write to its system without the
    // worker's governance: over TCP, even loopback, only with the token.
    if (options.token.empty()) {
      throw std::invalid_argument("listening on " + listen + " needs TURGON_CONNECTOR_TOKEN (or use unix:///path)");
    }
  }

  Service service(connector, options.token, std::chrono::seconds(options.ack_timeout_seconds));
  grpc::ServerBuilder builder;
  builder.AddListeningPort(listen, grpc::InsecureServerCredentials());
  builder.SetMaxReceiveMessageSize(16 << 20);
  builder.RegisterService(&service);
  std::unique_ptr<grpc::Server> server = builder.BuildAndStart();
  if (!server) throw std::runtime_error("cannot listen on " + listen);
  if (!sock.empty()) {
    // Only the pod's containers mount the socket's volume; still, not world-writable.
    ::chmod(sock.c_str(), 0660);
  }
  std::cerr << "turgon connector " << connector.Name() << " " << connector.Version() << " listening on " << listen
            << (options.token.empty() ? "" : " (token required)") << std::endl;

  std::signal(SIGTERM, OnSignal);
  std::signal(SIGINT, OnSignal);
  while (!stopping) std::this_thread::sleep_for(std::chrono::milliseconds(200));
  // Calls in flight finish, for up to ten seconds.
  server->Shutdown(std::chrono::system_clock::now() + std::chrono::seconds(10));
  if (!sock.empty()) std::filesystem::remove(sock);
}

}  // namespace turgon
