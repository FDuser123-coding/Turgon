# Turgon's C++ connector SDK and the file-ledger reference connector.
#   cmake -S connectors-cpp -B connectors-cpp/build -G Ninja && cmake --build connectors-cpp/build
#   ctest --test-dir connectors-cpp/build
# Needs gRPC and protobuf for C++ (Debian/Ubuntu: libgrpc++-dev
# protobuf-compiler-grpc), nlohmann-json3-dev, libssl-dev and libgtest-dev.
cmake_minimum_required(VERSION 3.22)
project(turgon_connectors_cpp LANGUAGES CXX)

set(CMAKE_CXX_STANDARD 20)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
if(NOT CMAKE_BUILD_TYPE)
  set(CMAKE_BUILD_TYPE RelWithDebInfo)
endif()
add_compile_options(-Wall -Wextra -Werror)

find_package(PkgConfig REQUIRED)
pkg_check_modules(GRPCPP REQUIRED IMPORTED_TARGET grpc++)
pkg_check_modules(PROTOBUF REQUIRED IMPORTED_TARGET protobuf)
find_package(OpenSSL REQUIRED)
find_package(nlohmann_json 3.10 REQUIRED)
find_program(PROTOC protoc REQUIRED)
find_program(GRPC_CPP_PLUGIN grpc_cpp_plugin REQUIRED)

# The protocol, generated from the same .proto the Go worker and the Java SDK use.
set(PROTO_DIR ${CMAKE_CURRENT_SOURCE_DIR}/../proto)
set(PROTO ${PROTO_DIR}/turgon/connector/v1/connector.proto)
set(GEN ${CMAKE_CURRENT_BINARY_DIR}/gen)
set(GEN_SRCS
  ${GEN}/turgon/connector/v1/connector.pb.cc
  ${GEN}/turgon/connector/v1/connector.grpc.pb.cc)
add_custom_command(
  OUTPUT ${GEN_SRCS}
  COMMAND ${CMAKE_COMMAND} -E make_directory ${GEN}
  COMMAND ${PROTOC} -I ${PROTO_DIR} --cpp_out=${GEN} --grpc_out=${GEN}
          --plugin=protoc-gen-grpc=${GRPC_CPP_PLUGIN} ${PROTO}
  DEPENDS ${PROTO}
  COMMENT "Generating the connector protocol")

add_library(turgon_connector_sdk
  ${GEN_SRCS}
  sdk/src/service.cc
  sdk/src/server.cc)
target_include_directories(turgon_connector_sdk
  PUBLIC sdk/include
  PRIVATE ${GEN} sdk/src)
# Generated code is not ours to keep warning-free.
set_source_files_properties(${GEN_SRCS} PROPERTIES COMPILE_OPTIONS "-Wno-all;-Wno-extra;-Wno-error")
target_link_libraries(turgon_connector_sdk
  PUBLIC PkgConfig::GRPCPP PkgConfig::PROTOBUF nlohmann_json::nlohmann_json
  PRIVATE OpenSSL::Crypto)

add_executable(turgon-connector-file-ledger file-ledger/main.cc)
target_link_libraries(turgon-connector-file-ledger PRIVATE turgon_connector_sdk)

enable_testing()
find_package(GTest)
if(GTest_FOUND)
  add_executable(sdk_test sdk/test/sdk_test.cc)
  target_include_directories(sdk_test PRIVATE ${GEN} sdk/src)
  target_link_libraries(sdk_test PRIVATE turgon_connector_sdk GTest::gtest_main)
  add_test(NAME sdk_test COMMAND sdk_test)
endif()
