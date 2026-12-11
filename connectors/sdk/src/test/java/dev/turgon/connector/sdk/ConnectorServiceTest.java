package dev.turgon.connector.sdk;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.node.ObjectNode;
import com.google.protobuf.ByteString;
import dev.turgon.connector.v1.ConfigureRequest;
import dev.turgon.connector.v1.ConfirmRequest;
import dev.turgon.connector.v1.ConnectorGrpc;
import dev.turgon.connector.v1.DescribeRequest;
import dev.turgon.connector.v1.ExportRecord;
import dev.turgon.connector.v1.ExportRequest;
import dev.turgon.connector.v1.InstanceRequest;
import dev.turgon.connector.v1.PollRequest;
import dev.turgon.connector.v1.Protocol;
import dev.turgon.connector.v1.ReadRequest;
import dev.turgon.connector.v1.HeaderValues;
import dev.turgon.connector.v1.ReceiveRequest;
import dev.turgon.connector.v1.WriteRequest;
import io.grpc.ManagedChannel;
import io.grpc.Metadata;
import io.grpc.Server;
import io.grpc.Status;
import io.grpc.StatusRuntimeException;
import io.grpc.netty.shaded.io.grpc.netty.NettyChannelBuilder;
import io.grpc.netty.shaded.io.netty.channel.MultiThreadIoEventLoopGroup;
import io.grpc.netty.shaded.io.netty.channel.epoll.EpollDomainSocketChannel;
import io.grpc.netty.shaded.io.netty.channel.epoll.EpollIoHandler;
import io.grpc.netty.shaded.io.netty.channel.unix.DomainSocketAddress;
import io.grpc.stub.MetadataUtils;
import java.nio.charset.StandardCharsets;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.EnumSet;
import java.util.Iterator;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.function.Consumer;
import org.apache.camel.builder.RouteBuilder;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;

class ConnectorServiceTest {

    /** An order system with one customer, its operations as Camel routes. */
    static final class Orders extends CamelEndpoint {
        static final Map<String, String> ORDERS = new ConcurrentHashMap<>();

        Orders() throws Exception {
            super("orders", new RouteBuilder() {
                @Override
                public void configure() {
                    from("direct:create-order").routeId("create-order").process(ex -> {
                        JsonNode p = ex.getIn().getBody(JsonNode.class);
                        String customer = p.path("customerId").asText();
                        if (customer.isEmpty()) {
                            throw new ConnectorException.Invalid("customerId is required");
                        }
                        if (!customer.equals("C-100")) {
                            throw new ConnectorException.Rejected("the customer is blocked for sales");
                        }
                        ObjectNode out = ConnectorService.JSON.createObjectNode();
                        switch (ex.getIn().getHeader(MODE, String.class)) {
                            case "simulate" -> out.put("testRun", true);
                            case "confirm" -> {
                                if (!ORDERS.containsValue(p.path("order").asText())) {
                                    throw new ConnectorException.NotFound("the order is not there");
                                }
                            }
                            default -> out.put("order", ORDERS.computeIfAbsent(
                                    ex.getIn().getHeader(IDEMPOTENCY_KEY, String.class), k -> "SO-" + (ORDERS.size() + 1)));
                        }
                        ex.getMessage().setBody(out);
                    });
                    from("direct:get-customer").routeId("get-customer").process(ex -> {
                        String id = ex.getIn().getHeader(ID, String.class);
                        if (!id.equals("C-100")) {
                            throw new ConnectorException.NotFound("no such customer");
                        }
                        ex.getMessage().setBody(ConnectorService.JSON.readTree("{\"id\":\"C-100\"}"));
                    });
                    from("direct:boom").routeId("boom").process(ex -> {
                        throw new IllegalStateException("the system timed out");
                    });
                }
            });
        }

        @Override
        public void confirm(String operation, JsonNode result) throws Exception {
            send("confirm", operation, ConnectorService.JSON.createObjectNode().put("customerId", "C-100").set("order", result.path("order")), null, null);
        }

        @Override
        public List<Event> poll(String event, long after, int limit) {
            List<Event> out = new ArrayList<>();
            for (long p = after + 1; p <= 3 && out.size() < limit; p++) {
                out.add(new Event("e" + p, p, event, ConnectorService.JSON.createObjectNode()));
            }
            return out;
        }

        @Override
        public void export(String name, Consumer<Map<String, String>> each) {
            each.accept(Map.of("id", "C-100"));
            each.accept(Map.of("id", "C-200"));
        }

        @Override
        public List<CheckResult> check() {
            return List.of(CheckResult.pass("system", "answers"));
        }

        static volatile StreamSink sink;
        static final java.util.concurrent.atomic.AtomicInteger CLOSED = new java.util.concurrent.atomic.AtomicInteger();

        @Override
        public Set<String> streams() {
            return Set.of("Order.Shipped");
        }

        @Override
        public Set<String> webhooks() {
            return Set.of("Order.Created");
        }

        @Override
        public List<Event> receive(String event, Map<String, List<String>> headers, byte[] body, java.time.Instant received) throws Exception {
            List<String> sig = headers.get("x-signature"); // looked up case-insensitively
            if (sig == null || !sig.get(0).equals("ok")) {
                throw new ConnectorException.Unauthenticated("the signature does not match");
            }
            return List.of(new Event("w1", 0, event, ConnectorService.JSON.readTree(body)));
        }

        @Override
        public AutoCloseable stream(String event, byte[] resume, StreamSink s) {
            sink = s;
            return CLOSED::incrementAndGet;
        }
    }

    static final class OrdersConnector implements Connector {
        final List<EndpointConfig> bound = new ArrayList<>();

        @Override
        public String name() {
            return "orders";
        }

        @Override
        public String version() {
            return "1.2.0";
        }

        @Override
        public Set<Capability> capabilities() {
            return EnumSet.allOf(Capability.class);
        }

        @Override
        public Endpoint bind(EndpointConfig config) throws Exception {
            if (!config.secret().equals("user:pw")) {
                throw new ConnectorException.Invalid("the secret is not user:password");
            }
            bound.add(config);
            return new Orders();
        }
    }

    @TempDir
    Path dir;
    Server server;
    ManagedChannel channel;
    MultiThreadIoEventLoopGroup group;
    OrdersConnector connector;
    ConnectorGrpc.ConnectorBlockingStub stub;

    @BeforeEach
    void start() throws Exception {
        connector = new OrdersConnector();
        Path sock = dir.resolve("orders.sock");
        server = ConnectorServer.build(connector, "unix://" + sock, "tok").start();
        group = new MultiThreadIoEventLoopGroup(1, EpollIoHandler.newFactory());
        channel = NettyChannelBuilder.forAddress(new DomainSocketAddress(sock.toString()))
                .channelType(EpollDomainSocketChannel.class).eventLoopGroup(group).usePlaintext().build();
        Metadata md = new Metadata();
        md.put(ConnectorServer.AUTHORIZATION, "Bearer tok");
        stub = ConnectorGrpc.newBlockingStub(channel).withInterceptors(MetadataUtils.newAttachHeadersInterceptor(md));
        Orders.ORDERS.clear();
    }

    @AfterEach
    void stop() {
        channel.shutdownNow();
        server.shutdownNow();
        group.shutdownGracefully();
    }

    static ByteString json(String s) {
        return ByteString.copyFrom(s, StandardCharsets.UTF_8);
    }

    void configure(String instance) {
        stub.configure(ConfigureRequest.newBuilder().setInstance(instance).setEndpoint("erp")
                .setSpec(json("{\"endpoint\":\"erp\",\"name\":\"orders\",\"version\":\"1.2.0\",\"config\":{\"client\":\"100\"}}"))
                .setSecret("user:pw").putSecrets("openbao://erp/hook", "whsec").build());
    }

    static Status.Code code(Runnable r) {
        return assertThrows(StatusRuntimeException.class, r::run).getStatus().getCode();
    }

    @Test
    void deterministicFailuresAreNotRetried() {
        // A payload the connector cannot read fails the same way every time.
        assertEquals(Status.Code.INVALID_ARGUMENT, ConnectorService.status(new NumberFormatException("For input string: \"1,5\"")).getStatus().getCode());
        assertEquals(Status.Code.INVALID_ARGUMENT, ConnectorService.status(new IllegalArgumentException("bad field")).getStatus().getCode());
        // The network is transient.
        assertEquals(Status.Code.UNAVAILABLE, ConnectorService.status(new java.io.IOException("reset")).getStatus().getCode());
        // Only the SDK says ABORTED (configure again and repeat the call): a
        // connector's own ABORTED must not repeat a write.
        assertEquals(Status.Code.UNAVAILABLE, ConnectorService.status(Status.ABORTED.withDescription("tx aborted").asRuntimeException()).getStatus().getCode());
        assertEquals(Status.Code.ABORTED, ConnectorService.status(new ConnectorService.NotConfigured("i")).getStatus().getCode());
    }

    @Test
    void receivesWebhooks() {
        var conf = stub.configure(ConfigureRequest.newBuilder().setInstance("erp-w").setEndpoint("erp")
                .setSpec(json("{\"endpoint\":\"erp\",\"name\":\"orders\",\"version\":\"1.2.0\"}")).setSecret("user:pw").build());
        assertEquals(List.of("Order.Created"), conf.getWebhookEventsList());
        var ok = ReceiveRequest.newBuilder().setInstance("erp-w").setEvent("Order.Created").setBody(json("{\"n\":1}"))
                .putHeaders("X-Signature", HeaderValues.newBuilder().addValues("ok").build()).setReceivedUnixMillis(System.currentTimeMillis());
        var r = stub.receive(ok.build());
        assertEquals(1, r.getEventsCount());
        assertEquals("w1", r.getEvents(0).getId());
        assertEquals(Status.Code.PERMISSION_DENIED, code(() -> stub.receive(ok.clone()
                .putHeaders("X-Signature", HeaderValues.newBuilder().addValues("forged").build()).build())));
        assertEquals(Status.Code.INVALID_ARGUMENT, code(() -> stub.receive(ok.clone().setEvent("Order.Shipped").build())));
        assertEquals(Status.Code.ABORTED, code(() -> stub.receive(ok.clone().setInstance("gone").build())));
    }

    @Test
    void servesTheProtocol() {
        var d = stub.describe(DescribeRequest.newBuilder().setProtocol(Protocol.PROTOCOL_V1).build());
        assertEquals("orders", d.getConnector());
        assertEquals("1.2.0", d.getVersion());
        assertEquals(List.of("simulate", "confirm", "read", "poll", "export", "check", "stream", "discover", "webhook"), d.getCapabilitiesList());

        configure("erp-1");
        EndpointConfig cfg = connector.bound.getFirst();
        assertEquals("erp", cfg.endpoint());
        assertEquals("100", cfg.config().path("client").asText());
        assertEquals("whsec", cfg.secrets().get("openbao://erp/hook"));
        assertTrue(!cfg.toString().contains("user:pw"));

        var w = WriteRequest.newBuilder().setInstance("erp-1").setOperation("create-order")
                .setIdempotencyKey("K1").setPayload(json("{\"customerId\":\"C-100\"}")).build();
        assertEquals("{\"testRun\":true}", stub.simulate(w).getResult().toStringUtf8());
        String result = stub.commit(w).getResult().toStringUtf8();
        assertEquals("{\"order\":\"SO-1\"}", result);
        assertEquals(result, stub.commit(w).getResult().toStringUtf8()); // the same key: the same order
        stub.confirm(ConfirmRequest.newBuilder().setInstance("erp-1").setOperation("create-order").setResult(json(result)).build());
        assertEquals(Status.Code.NOT_FOUND, code(() -> stub.confirm(ConfirmRequest.newBuilder().setInstance("erp-1")
                .setOperation("create-order").setResult(json("{\"order\":\"SO-9\"}")).build())));

        assertEquals(Status.Code.INVALID_ARGUMENT, code(() -> stub.commit(w.toBuilder().setPayload(json("{}")).build())));
        assertEquals(Status.Code.INVALID_ARGUMENT, code(() -> stub.commit(w.toBuilder().setPayload(json("{")).build())));
        assertEquals(Status.Code.INVALID_ARGUMENT, code(() -> stub.commit(w.toBuilder().setIdempotencyKey("").build())));
        assertEquals(Status.Code.INVALID_ARGUMENT, code(() -> stub.commit(w.toBuilder().setOperation("nope").build())));
        assertEquals(Status.Code.FAILED_PRECONDITION, code(() -> stub.commit(w.toBuilder().setPayload(json("{\"customerId\":\"C-9\"}")).build())));
        var boom = assertThrows(StatusRuntimeException.class, () -> stub.commit(w.toBuilder().setOperation("boom").build()));
        assertEquals(Status.Code.UNAVAILABLE, boom.getStatus().getCode());
        assertEquals("IllegalStateException: the system timed out", boom.getStatus().getDescription());

        assertEquals("{\"id\":\"C-100\"}", stub.read(ReadRequest.newBuilder().setInstance("erp-1")
                .setOperation("get-customer").setId("C-100").build()).getRecord().toStringUtf8());
        assertEquals(Status.Code.NOT_FOUND, code(() -> stub.read(ReadRequest.newBuilder().setInstance("erp-1")
                .setOperation("get-customer").setId("C-9").build())));

        var events = stub.poll(PollRequest.newBuilder().setInstance("erp-1").setEvent("Order.Created").setAfter(1).setLimit(10).build());
        assertEquals(2, events.getEventsCount());
        assertEquals(3, events.getEvents(1).getPosition());

        Iterator<ExportRecord> it = stub.export(ExportRequest.newBuilder().setInstance("erp-1").setName("customers").build());
        List<String> ids = new ArrayList<>();
        it.forEachRemaining(r -> ids.add(r.getFieldsMap().get("id")));
        assertEquals(List.of("C-100", "C-200"), ids);

        assertTrue(stub.check(InstanceRequest.newBuilder().setInstance("erp-1").build()).getResults(0).getOk());
    }

    @Test
    void unknownInstancesAreAborted() {
        var w = WriteRequest.newBuilder().setInstance("erp-1").setOperation("create-order").setIdempotencyKey("K1")
                .setPayload(json("{\"customerId\":\"C-100\"}")).build();
        assertEquals(Status.Code.ABORTED, code(() -> stub.commit(w)));
        configure("erp-1");
        stub.commit(w);
        stub.release(InstanceRequest.newBuilder().setInstance("erp-1").build());
        assertEquals(Status.Code.ABORTED, code(() -> stub.commit(w)));
    }

    @Test
    void refusesBadConfigurations() {
        assertEquals(Status.Code.INVALID_ARGUMENT, code(() -> stub.configure(ConfigureRequest.newBuilder().setInstance("x")
                .setSpec(json("{\"name\":\"other\"}")).setSecret("user:pw").build())));
        assertEquals(Status.Code.INVALID_ARGUMENT, code(() -> stub.configure(ConfigureRequest.newBuilder().setInstance("x")
                .setSpec(json("{\"name\":\"orders\"}")).setSecret("nope").build())));
        assertEquals(Status.Code.INVALID_ARGUMENT, code(() -> stub.configure(ConfigureRequest.newBuilder()
                .setSpec(json("{\"name\":\"orders\"}")).setSecret("user:pw").build())));
    }

    @Test
    void requiresTheToken() {
        var bare = ConnectorGrpc.newBlockingStub(channel);
        assertEquals(Status.Code.UNAUTHENTICATED, code(() -> bare.describe(DescribeRequest.getDefaultInstance())));
        Metadata md = new Metadata();
        md.put(ConnectorServer.AUTHORIZATION, "Bearer wrong");
        var wrong = bare.withInterceptors(MetadataUtils.newAttachHeadersInterceptor(md));
        assertEquals(Status.Code.UNAUTHENTICATED, code(() -> wrong.describe(DescribeRequest.getDefaultInstance())));
    }

    @Test
    void tcpNeedsAToken() throws Exception {
        assertThrows(IllegalArgumentException.class, () -> ConnectorServer.build(connector, "0.0.0.0:0", ""));
        assertThrows(IllegalArgumentException.class, () -> ConnectorServer.build(connector, "127.0.0.1:0", ""));
        ConnectorServer.build(connector, "127.0.0.1:0", "tok").start().shutdownNow();
        assertThrows(IllegalArgumentException.class, () -> ConnectorServer.build(connector, "nonsense", ""));
        assertThrows(IllegalArgumentException.class, () -> ConnectorServer.build(connector, "unix:///tmp/" + "x".repeat(120) + ".sock", ""));
    }

    /** A worker's end of a stream: batches arrive in a queue; acks are sent by hand. */
    static final class Worker implements io.grpc.stub.StreamObserver<dev.turgon.connector.v1.StreamBatch> {
        final java.util.concurrent.BlockingQueue<Object> got = new java.util.concurrent.LinkedBlockingQueue<>();
        io.grpc.stub.StreamObserver<dev.turgon.connector.v1.StreamRequest> send;

        @Override
        public void onNext(dev.turgon.connector.v1.StreamBatch b) {
            got.add(b);
        }

        @Override
        public void onError(Throwable t) {
            got.add(t);
        }

        @Override
        public void onCompleted() {
            got.add("done");
        }

        Object next() throws InterruptedException {
            return got.poll(10, java.util.concurrent.TimeUnit.SECONDS);
        }

        void ack(long batch) {
            send.onNext(dev.turgon.connector.v1.StreamRequest.newBuilder()
                    .setAck(dev.turgon.connector.v1.StreamAck.newBuilder().setBatch(batch)).build());
        }
    }

    Worker open(String instance, String event) {
        Metadata md = new Metadata();
        md.put(ConnectorServer.AUTHORIZATION, "Bearer tok");
        var async = ConnectorGrpc.newStub(channel).withInterceptors(MetadataUtils.newAttachHeadersInterceptor(md));
        Worker w = new Worker();
        w.send = async.stream(w);
        w.send.onNext(dev.turgon.connector.v1.StreamRequest.newBuilder().setOpen(
                dev.turgon.connector.v1.StreamOpen.newBuilder().setInstance(instance).setEvent(event)).build());
        return w;
    }

    @Test
    void streamsPushedEventsUntilTheWorkerStoresThem() throws Exception {
        Orders.sink = null;
        Orders.CLOSED.set(0);
        configure("erp-1");
        assertEquals(List.of("Order.Shipped"), stub.configure(ConfigureRequest.newBuilder().setInstance("erp-2").setEndpoint("erp")
                .setSpec(json("{\"name\":\"orders\"}")).setSecret("user:pw").build()).getStreamedEventsList());
        Worker w = open("erp-1", "Order.Shipped");
        for (int i = 0; i < 100 && Orders.sink == null; i++) {
            Thread.sleep(20);
        }
        StreamSink sink = Orders.sink;
        assertTrue(sink != null && sink.open());

        // deliver returns only once the worker acknowledges.
        var delivered = java.util.concurrent.CompletableFuture.runAsync(() -> {
            try {
                sink.deliver(List.of(new Event("idoc-1", 0, "Order.Shipped", ConnectorService.JSON.readTree("{\"docnum\":\"1\"}"))), null);
            } catch (Exception e) {
                throw new RuntimeException(e);
            }
        });
        var batch = (dev.turgon.connector.v1.StreamBatch) w.next();
        assertEquals("idoc-1", batch.getEvents(0).getId());
        Thread.sleep(100);
        assertFalse(delivered.isDone(), "delivered before the worker stored it");
        w.ack(batch.getBatch());
        delivered.get(10, java.util.concurrent.TimeUnit.SECONDS);

        // The worker goes away without acknowledging: deliver fails, so the
        // system keeps the event; the subscription is closed.
        var lost = java.util.concurrent.CompletableFuture.runAsync(() -> {
            try {
                sink.deliver(List.of(new Event("idoc-2", 0, "Order.Shipped", ConnectorService.JSON.nullNode())), null);
            } catch (Exception e) {
                throw new RuntimeException(e);
            }
        });
        w.next();
        w.send.onError(new RuntimeException("worker crashed"));
        var failed = assertThrows(java.util.concurrent.ExecutionException.class, () -> lost.get(10, java.util.concurrent.TimeUnit.SECONDS));
        assertTrue(failed.getCause().getMessage().contains("closed"), failed.toString());
        for (int i = 0; i < 100 && Orders.CLOSED.get() == 0; i++) {
            Thread.sleep(20);
        }
        assertEquals(1, Orders.CLOSED.get());
        assertFalse(sink.open());
        assertThrows(Exception.class, () -> sink.deliver(List.of(), null));
    }

    @Test
    void ackTimeout() throws Exception {
        java.time.Duration was = ConnectorService.ackTimeout;
        ConnectorService.ackTimeout = java.time.Duration.ofMillis(200);
        try {
            configure("erp-1");
            Worker w = open("erp-1", "Order.Shipped");
            for (int i = 0; i < 100 && (Orders.sink == null || !Orders.sink.open()); i++) {
                Thread.sleep(20);
            }
            var e = assertThrows(IllegalStateException.class, () -> Orders.sink.deliver(List.of(), null));
            assertTrue(e.getMessage().contains("did not store"), e.getMessage());
            w.send.onCompleted();
        } finally {
            ConnectorService.ackTimeout = was;
        }
    }

    @Test
    void refusesStreamsItCannotOpen() throws Exception {
        Worker unknown = open("nope", "Order.Shipped");
        assertEquals(Status.Code.ABORTED, Status.fromThrowable((Throwable) unknown.next()).getCode());
        configure("erp-1");
        Worker polled = open("erp-1", "Order.Created");
        assertEquals(Status.Code.INVALID_ARGUMENT, Status.fromThrowable((Throwable) polled.next()).getCode());
    }
}
