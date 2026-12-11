package dev.turgon.connector.mainframe;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ObjectNode;
import dev.turgon.connector.sdk.CheckResult;
import dev.turgon.connector.sdk.ConnectorException;
import dev.turgon.connector.sdk.Endpoint;
import java.time.Duration;
import java.util.ArrayList;
import java.util.List;
import java.util.ServiceLoader;

/**
 * Operations that call mainframe programs with copybook records: a write
 * sends its payload (COBOL field names, {@code {"CUST-NO": 1000, ...}}) with
 * the idempotency key in the program's keyField, a read sends its ID in
 * idField; each answers the program's reply record as JSON, or fails with
 * its status field's message. The dry run encodes the record without
 * calling anything, so a field that does not fit is refused before the
 * write.
 */
final class MainframeEndpoint implements Endpoint {
    private static final ObjectMapper JSON = new ObjectMapper();

    private final MainframeConfig cfg;
    private final String secret;
    private Transport transport;

    MainframeEndpoint(MainframeConfig cfg, String secret) {
        this.cfg = cfg;
        this.secret = secret;
    }

    static TransportProvider provider(String name) throws ConnectorException.Invalid {
        for (TransportProvider p : ServiceLoader.load(TransportProvider.class)) {
            if (p.name().equals(name)) {
                return p;
            }
        }
        throw new ConnectorException.Invalid("no transport " + name + " is installed");
    }

    /**
     * The transport's provider: the configured one, or the one
     * TURGON_MAINFRAME_TRANSPORT names (the sidecar's environment, set by
     * whoever runs it: a demo runs the production connection on the fake).
     */
    private String transportName() {
        String override = System.getenv("TURGON_MAINFRAME_TRANSPORT");
        return override == null || override.isBlank() ? cfg.transport() : override;
    }

    private synchronized Transport transport() throws Exception {
        if (transport == null) {
            TransportProvider p = provider(transportName());
            if (!p.available()) {
                throw new ConnectorException.Invalid("transport " + p.name() + " is not available: " + p.unavailableFix());
            }
            transport = p.open(cfg, secret);
        }
        return transport;
    }

    private MainframeConfig.Program program(String op, boolean write) throws ConnectorException {
        MainframeConfig.Program p = cfg.programs().get(op);
        if (p == null) {
            throw new ConnectorException.Unsupported("operation " + op);
        }
        if (p.write() != write) {
            throw new ConnectorException.Invalid(op + " is a " + (p.write() ? "write" : "read"));
        }
        return p;
    }

    private JsonNode call(MainframeConfig.Program p, ObjectNode doc) throws Exception {
        byte[] rec = p.request().encode(doc);
        byte[] reply;
        Transport t = transport();
        try {
            reply = t.call(p.program(), rec, Duration.ofSeconds(cfg.timeoutSeconds()));
        } catch (Transport.NoReply | Transport.ProgramFailed e) {
            throw e; // the connection is fine: other calls go on using it
        } catch (Exception e) {
            dropTransport(t); // a broken connection is opened again on the next call
            throw e;
        }
        ObjectNode out = p.reply().decode(reply);
        if (!p.statusField().isEmpty()) {
            String status = out.path(p.statusField()).asText("");
            if (!p.ok().contains(status)) {
                String msg = p.messageField().isEmpty() ? "" : out.path(p.messageField()).asText("");
                String text = p.program() + " answered " + p.statusField() + " " + status + (msg.isEmpty() ? "" : ": " + msg);
                if (p.notFound().contains(status)) {
                    throw new ConnectorException.NotFound(text);
                }
                throw new ConnectorException.Rejected(text);
            }
        }
        return out;
    }

    private static ObjectNode copy(JsonNode payload) throws ConnectorException.Invalid {
        if (payload == null || !payload.isObject()) {
            throw new ConnectorException.Invalid("the payload must be an object of the copybook's fields");
        }
        return payload.deepCopy();
    }

    @Override
    public JsonNode simulate(String operation, JsonNode payload) throws Exception {
        MainframeConfig.Program p = program(operation, true);
        ObjectNode doc = copy(payload);
        byte[] rec = p.request().encode(doc);
        ObjectNode out = JSON.createObjectNode();
        out.put("program", p.program()).put("bytes", rec.length).put("testRun", false)
                .put("note", "the record is encoded and checked here; the program runs on commit");
        out.set("record", p.request().decode(rec));
        return out;
    }

    @Override
    public JsonNode commit(String operation, String idempotencyKey, JsonNode payload) throws Exception {
        MainframeConfig.Program p = program(operation, true);
        ObjectNode doc = copy(payload);
        if (!p.keyField().isEmpty()) {
            if (idempotencyKey == null || idempotencyKey.isEmpty()) {
                throw new ConnectorException.Invalid(operation + " puts the idempotency key in " + p.keyField() + ", and the write has none");
            }
            doc.put(p.keyField(), fit(idempotencyKey, p.request().field(p.keyField()).length()));
        }
        return call(p, doc);
    }

    /**
     * The key as it fits the field: as it is when it fits, otherwise cut,
     * with a hash of the whole key at its end, so the same key always
     * gives the same value and different keys stay apart.
     */
    static String fit(String key, int len) {
        if (key.length() <= len) {
            return key;
        }
        try {
            byte[] h = java.security.MessageDigest.getInstance("SHA-256").digest(key.getBytes(java.nio.charset.StandardCharsets.UTF_8));
            String hash = java.util.HexFormat.of().formatHex(h, 0, 5);
            return key.substring(0, len - hash.length() - 1) + "-" + hash; // "-" is in every EBCDIC code page
        } catch (java.security.NoSuchAlgorithmException e) {
            throw new IllegalStateException(e);
        }
    }

    @Override
    public JsonNode read(String operation, String id) throws Exception {
        MainframeConfig.Program p = program(operation, false);
        ObjectNode doc = JSON.createObjectNode();
        doc.put(p.idField(), id);
        return call(p, doc);
    }

    @Override
    public List<CheckResult> check() {
        List<CheckResult> out = new ArrayList<>();
        try {
            TransportProvider p = provider(transportName());
            if (!p.available()) {
                return List.of(CheckResult.fail("transport " + p.name(), "its client library is not on the class path", p.unavailableFix()));
            }
            out.add(CheckResult.pass("transport " + p.name(), "connected to " + transport().describe()));
        } catch (Exception e) {
            return List.of(CheckResult.fail("transport " + cfg.transport(), String.valueOf(e.getMessage()),
                    cfg.transport().equals("mq") ? "check the queue manager, channel and credentials, and that the user may put to the request queue"
                            : "check the system, the user's authority to the data queues, and that the dispatcher job is active"));
        }
        for (var e : cfg.programs().entrySet()) {
            out.add(CheckResult.pass("program " + e.getValue().program(), e.getKey() + ": request " + e.getValue().request().length()
                    + " bytes, reply " + e.getValue().reply().length() + " bytes (" + cfg.encoding() + ")"));
        }
        return out;
    }

    /** Drops the transport that failed, unless another call already replaced it. */
    private synchronized void dropTransport(Transport failed) {
        if (transport == failed && transport != null) {
            try {
                transport.close();
            } catch (Exception ignored) {
                // it is being dropped because it failed
            }
            transport = null;
        }
    }

    @Override
    public synchronized void close() throws Exception {
        if (transport != null) {
            transport.close();
        }
    }
}
