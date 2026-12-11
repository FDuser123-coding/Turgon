// file-ledger: a reference connector in C++. It writes records to an
// append-only ledger file the way a legacy batch system takes them (one
// JSON line per record), and polls what other systems append to it.
//
// Its configuration: {"path": "/var/lib/ledger/orders.jsonl"}. Operations:
//   append  commit a record (an object); the idempotency key is kept on its
//           line, so a retried write returns the line it already wrote
//   get     read a record by the id append returned
// Events: "Appended", one per line, its position the line's number.
#include <sys/file.h>
#include <unistd.h>

#include <chrono>
#include <filesystem>
#include <fstream>
#include <iostream>
#include <mutex>
#include <sstream>
#include <string>

#include "turgon/connector.h"

namespace {

using turgon::Json;

// Lines are {"seq": n, "key": "...", "at": "...", "record": {...}}.
class Ledger final : public turgon::Endpoint {
 public:
  explicit Ledger(std::filesystem::path path) : path_(std::move(path)) {}

  Json Simulate(const std::string& operation, const Json& payload) override {
    Validate(operation, payload);
    std::lock_guard<std::mutex> lock(mu_);
    return {{"seq", Lines().size() + 1}, {"record", payload}, {"dryRun", true}};
  }

  Json Commit(const std::string& operation, const std::string& key, const Json& payload) override {
    Validate(operation, payload);
    std::lock_guard<std::mutex> lock(mu_);
    // The file lock keeps two sidecars on one ledger from interleaving.
    Locked file(path_);
    auto lines = Lines();
    for (const auto& l : lines) {
      if (l.value("key", "") == key) return Result(l, true);
    }
    Json line = {{"seq", lines.size() + 1}, {"key", key}, {"at", Now()}, {"record", payload}};
    std::ofstream out(path_, std::ios::app);
    out << line.dump() << '\n';
    out.flush();
    if (!out) throw std::runtime_error("cannot append to the ledger");
    return Result(line, false);
  }

  void Confirm(const std::string&, const Json& result) override {
    Read("get", std::to_string(result.value("id", 0)));
  }

  Json Read(const std::string& operation, const std::string& id) override {
    if (operation != "get") throw turgon::Invalid("no read operation " + operation + ": get");
    int64_t seq = 0;
    try {
      seq = std::stoll(id);
    } catch (...) {
      throw turgon::Invalid("the id is not a line number");
    }
    std::lock_guard<std::mutex> lock(mu_);
    for (const auto& l : Lines()) {
      if (l.value("seq", 0) == seq) return {{"id", seq}, {"at", l["at"]}, {"record", l["record"]}};
    }
    throw turgon::NotFound("no line " + id);
  }

  std::vector<turgon::Event> Poll(const std::string& event, int64_t after, int32_t limit) override {
    if (event != "Appended") throw turgon::Invalid("no event " + event + ": Appended");
    std::lock_guard<std::mutex> lock(mu_);
    std::vector<turgon::Event> out;
    for (const auto& l : Lines()) {
      int64_t seq = l.value("seq", 0);
      if (seq <= after) continue;
      if (static_cast<int32_t>(out.size()) >= limit) break;
      out.push_back({"line:" + std::to_string(seq), seq, event, {{"id", seq}, {"record", l["record"]}}, false});
    }
    return out;
  }

  std::vector<turgon::CheckResult> Check() override {
    std::lock_guard<std::mutex> lock(mu_);
    auto dir = path_.parent_path();
    bool writable = ::access(dir.c_str(), W_OK) == 0;
    std::vector<turgon::CheckResult> out{
        {"directory", writable, writable ? dir.string() + " is writable" : dir.string() + " is not writable",
         writable ? "" : "mount a volume the connector's user can write"},
    };
    if (writable) out.push_back({"ledger", true, std::to_string(Lines().size()) + " lines", ""});
    return out;
  }

 private:
  // An exclusive lock on the ledger for one commit.
  struct Locked {
    explicit Locked(const std::filesystem::path& p) {
      fd = ::open((p.string() + ".lock").c_str(), O_CREAT | O_RDWR, 0600);
      if (fd < 0 || ::flock(fd, LOCK_EX) != 0) throw std::runtime_error("cannot lock the ledger");
    }
    ~Locked() {
      if (fd >= 0) ::close(fd);
    }
    int fd = -1;
  };

  static void Validate(const std::string& operation, const Json& payload) {
    if (operation != "append") throw turgon::Invalid("no write operation " + operation + ": append");
    if (!payload.is_object() || payload.empty()) throw turgon::Invalid("the record must be a non-empty object");
  }

  static Json Result(const Json& line, bool existing) {
    Json r = {{"id", line["seq"]}, {"at", line["at"]}};
    if (existing) r["existing"] = true;
    return r;
  }

  static std::string Now() {
    auto t = std::chrono::system_clock::to_time_t(std::chrono::system_clock::now());
    char buf[32];
    std::strftime(buf, sizeof buf, "%Y-%m-%dT%H:%M:%SZ", std::gmtime(&t));
    return buf;
  }

  std::vector<Json> Lines() const {
    std::vector<Json> out;
    std::ifstream in(path_);
    std::string line;
    while (std::getline(in, line)) {
      if (line.empty()) continue;
      out.push_back(turgon::ParseJson(line, "a ledger line"));
    }
    return out;
  }

  std::filesystem::path path_;
  std::mutex mu_;
};

class FileLedger final : public turgon::Connector {
 public:
  std::string Name() const override { return "file-ledger"; }
  std::string Version() const override { return "0.1.0"; }
  std::set<std::string> Capabilities() const override { return {"simulate", "confirm", "read", "poll", "check"}; }

  std::unique_ptr<turgon::Endpoint> Bind(const turgon::EndpointConfig& cfg) override {
    std::string path = cfg.config.value("path", "");
    if (path.empty() || path.front() != '/') throw turgon::Invalid("config.path must be an absolute file path");
    return std::make_unique<Ledger>(path);
  }
};

}  // namespace

int main() {
  FileLedger connector;
  try {
    turgon::Serve(connector, turgon::OptionsFromEnv(connector));
  } catch (const std::exception& e) {
    std::cerr << "turgon connector file-ledger: " << e.what() << std::endl;
    return 1;
  }
  return 0;
}
