package dev.turgon.connector.sdk;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.google.protobuf.ByteString;
import dev.turgon.connector.v1.CheckResponse;
import dev.turgon.connector.v1.ConfigureRequest;
import dev.turgon.connector.v1.ConfigureResponse;
import dev.turgon.connector.v1.ConfirmRequest;
import dev.turgon.connector.v1.ConfirmResponse;
import dev.turgon.connector.v1.ConnectorGrpc;
import dev.turgon.connector.v1.DescribeRequest;
import dev.turgon.connector.v1.DescribeResponse;
import dev.turgon.connector.v1.ExportRecord;
import dev.turgon.connector.v1.ExportRequest;
import dev.turgon.connector.v1.InstanceRequest;
import dev.turgon.connector.v1.PollRequest;
import dev.turgon.connector.v1.PollResponse;
import dev.turgon.connector.v1.Protocol;
import dev.turgon.connector.v1.ReadRequest;
import dev.turgon.connector.v1.ReadResponse;
import dev.turgon.connector.v1.ReceiveRequest;
import dev.turgon.connector.v1.ReceiveResponse;
import dev.turgon.connector.v1.ReleaseResponse;
import dev.turgon.connector.v1.WriteRequest;
import dev.turgon.connector.v1.WriteResponse;
import dev.turgon.connector.v1.StreamBatch;
import dev.turgon.connector.v1.StreamOpen;
import dev.turgon.connector.v1.StreamRequest;
import io.grpc.Status;
import io.grpc.StatusRuntimeException;
import io.grpc.stub.ServerCallStreamObserver;
import io.grpc.stub.StreamObserver;
import java.io.IOException;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.TimeoutException;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.CompletableFuture;
import java.util.List;
import java.time.Duration;
import java.util.Map;
import java.util.concurrent.ConcurrentHashMap;
import java.util.logging.Level;
import java.util.logging.Logger;

/**
 * Serves one connector over the connector protocol. Requests name an
 * instance the worker configured; an unknown one (the sidecar restarted)
 * answers ABORTED, and the worker configures it again.
 */
public final class ConnectorService extends ConnectorGrpc.ConnectorImplBase {
    private static final Logger LOG = Logger.getLogger(ConnectorService.class.getName());
    // Decimals stay exact (a COMP-3 amount of 16 digits does not survive a double).
    static final ObjectMapper JSON = new ObjectMapper().enable(com.fasterxml.jackson.databind.DeserializationFeature.USE_BIG_DECIMAL_FOR_FLOATS);

    private final Connector connector;
    private final Map<String, Endpoint> instances = new ConcurrentHashMap<>();

    public ConnectorService(Connector connector) {
        this.connector = connector;
    }

    /** The number of configured instances. */
    public int instances() {
        return instances.size();
    }

    @FunctionalInterface
    private interface Call<T> {
        T run() throws Exception;
    }

    private static <T> void answer(StreamObserver<T> out, Call<T> call) {
        T value;
        try {
            value = call.run();
        } catch (Exception e) {
            out.onError(status(e));
            return;
        }
        out.onNext(value);
        out.onCompleted();
    }

    /** The instance is not configured (the sidecar restarted): ABORTED, and the worker configures it again. */
    static final class NotConfigured extends RuntimeException {
        private static final long serialVersionUID = 1L;

        NotConfigured(String id) {
            super("instance " + id + " is not configured");
        }
    }

    /** Maps an exception to the status the protocol defines for it. */
    static StatusRuntimeException status(Throwable e) {
        if (e instanceof StatusRuntimeException s) {
            // ABORTED makes the worker configure the instance again and
            // repeat the call: only the SDK's own NotConfigured may say it,
            // or a connector's status would repeat a write.
            return s.getStatus().getCode() == Status.Code.ABORTED
                    ? Status.UNAVAILABLE.withDescription(s.getStatus().getDescription()).asRuntimeException() : s;
        }
        Status s = switch (e) {
            case NotConfigured x -> Status.ABORTED;
            case ConnectorException.Invalid x -> Status.INVALID_ARGUMENT;
            case ConnectorException.Rejected x -> Status.FAILED_PRECONDITION;
            case ConnectorException.NotFound x -> Status.NOT_FOUND;
            case ConnectorException.Unsupported x -> Status.UNIMPLEMENTED;
            case ConnectorException.Unauthenticated x -> Status.PERMISSION_DENIED;
            // The same input fails the same way every time: a payload the
            // connector cannot read (a number that does not parse, a field
            // of the wrong type). Not retried.
            case IllegalArgumentException x -> Status.INVALID_ARGUMENT;
            case com.fasterxml.jackson.core.JsonProcessingException x -> Status.INVALID_ARGUMENT;
            default -> {
                if (e instanceof java.io.IOException) {
                    // The network or the system (throttled, down): expected, and retried by the worker.
                    LOG.log(Level.WARNING, "connector call failed, the worker retries: {0}: {1}",
                            new Object[] {e.getClass().getSimpleName(), e.getMessage()});
                } else {
                    LOG.log(Level.WARNING, "connector call failed", e);
                }
                yield Status.UNAVAILABLE;
            }
        };
        String msg = e instanceof ConnectorException || e instanceof NotConfigured ? e.getMessage() : e.getClass().getSimpleName() + ": " + e.getMessage();
        return s.withDescription(msg).asRuntimeException();
    }

    private Endpoint instance(String id) {
        Endpoint e = instances.get(id);
        if (e == null) {
            throw new NotConfigured(id);
        }
        return e;
    }

    private static JsonNode json(ByteString b, String what) throws ConnectorException.Invalid {
        if (b.isEmpty()) {
            return JSON.nullNode();
        }
        try {
            return JSON.readTree(b.toByteArray());
        } catch (IOException e) {
            throw new ConnectorException.Invalid(what + " is not JSON");
        }
    }

    private static ByteString bytes(JsonNode n) throws IOException {
        return n == null ? ByteString.EMPTY : ByteString.copyFrom(JSON.writeValueAsBytes(n));
    }

    @Override
    public void describe(DescribeRequest req, StreamObserver<DescribeResponse> out) {
        answer(out, () -> {
            var b = DescribeResponse.newBuilder().setProtocol(Protocol.PROTOCOL_V1)
                    .setConnector(connector.name()).setVersion(connector.version());
            connector.capabilities().forEach(c -> b.addCapabilities(c.wire()));
            return b.build();
        });
    }

    @Override
    public void configure(ConfigureRequest req, StreamObserver<ConfigureResponse> out) {
        answer(out, () -> {
            if (req.getInstance().isEmpty()) {
                throw new ConnectorException.Invalid("the instance has no ID");
            }
            JsonNode spec = json(req.getSpec(), "the spec");
            if (!connector.name().equals(spec.path("name").asText())) {
                throw new ConnectorException.Invalid("the spec is for connector " + spec.path("name").asText() + ", this is " + connector.name());
            }
            var cfg = new EndpointConfig(req.getEndpoint(), spec.path("name").asText(), spec.path("version").asText(),
                    spec.get("config"), req.getSecret(), req.getSecretsMap());
            Endpoint e = connector.bind(cfg);
            Endpoint old = instances.put(req.getInstance(), e);
            if (old != null) {
                close(old);
            }
            LOG.info(() -> "configured " + cfg.endpoint() + " as " + req.getInstance());
            return ConfigureResponse.newBuilder().addAllStreamedEvents(e.streams().stream().sorted().toList())
                    .addAllWebhookEvents(e.webhooks().stream().sorted().toList()).putAllWebhookErrors(e.webhookErrors()).build();
        });
    }

    private static void close(Endpoint e) {
        try {
            e.close();
        } catch (Exception x) {
            LOG.log(Level.WARNING, "closing an endpoint failed", x);
        }
    }

    @Override
    public void release(InstanceRequest req, StreamObserver<ReleaseResponse> out) {
        answer(out, () -> {
            Endpoint e = instances.remove(req.getInstance());
            if (e != null) {
                close(e);
            }
            return ReleaseResponse.getDefaultInstance();
        });
    }

    @Override
    public void check(InstanceRequest req, StreamObserver<CheckResponse> out) {
        answer(out, () -> {
            var b = CheckResponse.newBuilder();
            for (CheckResult r : instance(req.getInstance()).check()) {
                b.addResults(dev.turgon.connector.v1.CheckResult.newBuilder().setName(r.name()).setOk(r.ok())
                        .setDetail(r.detail() == null ? "" : r.detail()).setFix(r.fix() == null ? "" : r.fix()));
            }
            return b.build();
        });
    }

    @Override
    public void simulate(WriteRequest req, StreamObserver<WriteResponse> out) {
        answer(out, () -> WriteResponse.newBuilder()
                .setResult(bytes(instance(req.getInstance()).simulate(req.getOperation(), json(req.getPayload(), "the payload"))))
                .build());
    }

    @Override
    public void commit(WriteRequest req, StreamObserver<WriteResponse> out) {
        answer(out, () -> {
            if (req.getIdempotencyKey().isEmpty()) {
                throw new ConnectorException.Invalid("the write has no idempotency key");
            }
            return WriteResponse.newBuilder().setResult(bytes(instance(req.getInstance())
                    .commit(req.getOperation(), req.getIdempotencyKey(), json(req.getPayload(), "the payload")))).build();
        });
    }

    @Override
    public void confirm(ConfirmRequest req, StreamObserver<ConfirmResponse> out) {
        answer(out, () -> {
            instance(req.getInstance()).confirm(req.getOperation(), json(req.getResult(), "the result"));
            return ConfirmResponse.getDefaultInstance();
        });
    }

    @Override
    public void discover(dev.turgon.connector.v1.DiscoverRequest req, StreamObserver<dev.turgon.connector.v1.DiscoverResponse> out) {
        answer(out, () -> dev.turgon.connector.v1.DiscoverResponse.newBuilder()
                .setCatalog(bytes(instance(req.getInstance()).discover(req.getObjectsList()))).build());
    }

    @Override
    public void read(ReadRequest req, StreamObserver<ReadResponse> out) {
        answer(out, () -> ReadResponse.newBuilder()
                .setRecord(bytes(instance(req.getInstance()).read(req.getOperation(), req.getId()))).build());
    }

    @Override
    public void poll(PollRequest req, StreamObserver<PollResponse> out) {
        answer(out, () -> {
            var b = PollResponse.newBuilder();
            for (Event e : instance(req.getInstance()).poll(req.getEvent(), req.getAfter(), req.getLimit())) {
                b.addEvents(dev.turgon.connector.v1.Event.newBuilder().setId(e.id()).setPosition(e.position())
                        .setName(e.name()).setPayload(bytes(e.payload())).setSkip(e.skip()));
            }
            return b.build();
        });
    }

    @Override
    public void receive(ReceiveRequest req, StreamObserver<ReceiveResponse> out) {
        answer(out, () -> {
            Endpoint e = instance(req.getInstance());
            if (!e.webhooks().contains(req.getEvent())) {
                throw new ConnectorException.Invalid("event " + req.getEvent() + " is not configured to arrive by webhook");
            }
            java.util.Map<String, java.util.List<String>> headers = new java.util.TreeMap<>(String.CASE_INSENSITIVE_ORDER);
            req.getHeadersMap().forEach((k, v) -> headers.put(k, v.getValuesList()));
            var b = ReceiveResponse.newBuilder();
            for (Event ev : e.receive(req.getEvent(), headers, req.getBody().toByteArray(), java.time.Instant.ofEpochMilli(req.getReceivedUnixMillis()))) {
                b.addEvents(dev.turgon.connector.v1.Event.newBuilder().setId(ev.id()).setName(ev.name()).setPayload(bytes(ev.payload())));
            }
            return b.build();
        });
    }

    @Override
    public void export(ExportRequest req, StreamObserver<ExportRecord> out) {
        var call = (ServerCallStreamObserver<ExportRecord>) out;
        try {
            instance(req.getInstance()).export(req.getName(), rec -> {
                if (call.isCancelled()) {
                    throw Status.CANCELLED.withDescription("the worker stopped reading").asRuntimeException();
                }
                out.onNext(ExportRecord.newBuilder().putAllFields(rec).build());
            });
        } catch (Exception e) {
            out.onError(status(e));
            return;
        }
        out.onCompleted();
    }

    /** How long a pushed batch waits for the worker to store it. */
    static volatile Duration ackTimeout = Duration.ofSeconds(60);

    @Override
    public StreamObserver<StreamRequest> stream(StreamObserver<StreamBatch> out) {
        var call = (ServerCallStreamObserver<StreamBatch>) out;
        return new StreamObserver<StreamRequest>() {
            final Map<Long, CompletableFuture<Void>> pending = new ConcurrentHashMap<>();
            final AtomicLong next = new AtomicLong();
            volatile boolean closed;
            volatile AutoCloseable subscription;

            final StreamSink sink = new StreamSink() {
                @Override
                public void deliver(List<Event> events, byte[] resume) throws Exception {
                    if (closed) {
                        throw new IllegalStateException("the worker's stream is closed");
                    }
                    long id = next.incrementAndGet();
                    var acked = new CompletableFuture<Void>();
                    pending.put(id, acked);
                    var b = StreamBatch.newBuilder().setBatch(id);
                    if (resume != null) {
                        b.setResume(ByteString.copyFrom(resume));
                    }
                    for (Event e : events) {
                        b.addEvents(dev.turgon.connector.v1.Event.newBuilder().setId(e.id()).setPosition(e.position())
                                .setName(e.name()).setPayload(bytes(e.payload())));
                    }
                    try {
                        synchronized (out) {
                            out.onNext(b.build());
                        }
                        acked.get(ackTimeout.toMillis(), TimeUnit.MILLISECONDS);
                    } catch (TimeoutException e) {
                        throw new IllegalStateException("the worker did not store the batch in " + ackTimeout.toSeconds() + "s");
                    } catch (ExecutionException e) {
                        throw new IllegalStateException("the worker's stream closed before it stored the batch");
                    } finally {
                        pending.remove(id);
                    }
                }

                @Override
                public boolean open() {
                    return !closed;
                }
            };

            void close() {
                if (closed) {
                    return;
                }
                closed = true;
                pending.values().forEach(f -> f.completeExceptionally(new IllegalStateException("closed")));
                AutoCloseable s = subscription;
                if (s != null) {
                    try {
                        s.close();
                    } catch (Exception e) {
                        LOG.log(Level.WARNING, "closing a subscription failed", e);
                    }
                }
            }

            {
                call.setOnCancelHandler(this::close);
            }

            @Override
            public void onNext(StreamRequest req) {
                switch (req.getRequestCase()) {
                    case OPEN -> {
                        if (subscription != null) {
                            out.onError(Status.INVALID_ARGUMENT.withDescription("the stream is already open").asRuntimeException());
                            return;
                        }
                        try {
                            StreamOpen o = req.getOpen();
                            Endpoint e = instance(o.getInstance());
                            if (!e.streams().contains(o.getEvent())) {
                                throw new ConnectorException.Invalid("event " + o.getEvent() + " does not arrive by stream");
                            }
                            AutoCloseable sub = e.stream(o.getEvent(), o.getResume().toByteArray(), sink);
                            subscription = sub;
                            if (closed) {
                                // The worker cancelled while it opened: close() saw no subscription.
                                sub.close();
                            }
                            LOG.info(() -> "streaming " + o.getEvent() + " to the worker");
                        } catch (Exception x) {
                            closed = true;
                            out.onError(status(x));
                        }
                    }
                    case ACK -> {
                        var f = pending.get(req.getAck().getBatch());
                        if (f != null) {
                            f.complete(null);
                        }
                    }
                    default -> out.onError(Status.INVALID_ARGUMENT.withDescription("open the stream first").asRuntimeException());
                }
            }

            @Override
            public void onError(Throwable t) {
                close();
            }

            @Override
            public void onCompleted() {
                close();
                synchronized (out) {
                    out.onCompleted();
                }
            }
        };
    }
}
