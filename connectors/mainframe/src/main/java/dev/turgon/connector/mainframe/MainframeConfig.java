package dev.turgon.connector.mainframe;

import com.fasterxml.jackson.databind.JsonNode;
import dev.turgon.connector.sdk.ConnectorException;
import dev.turgon.connector.sdk.EndpointConfig;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * An endpoint's configuration (the connection's {@code config}):
 *
 * <pre>
 * transport: mq                      # mq (z/OS: CICS through the DPL bridge, IMS through OTMA), or dtaq (IBM i)
 * encoding: IBM037                   # the records' code page (IBM280 for Italian IBM i, US-ASCII for tests)
 * timeoutSeconds: 30
 * mq:                                # transport mq; the secret is "user:password"
 *   host: mvs1.acme.local
 *   port: 1414
 *   channel: TURGON.SVRCONN
 *   queueManager: QM01
 *   requestQueue: SYSTEM.CICS.BRIDGE.QUEUE
 *   replyQueue: TURGON.REPLY
 * dtaq:                              # transport dtaq; the secret is "user:password"
 *   system: ibmi.acme.local
 *   library: TURGON
 *   requestQueue: REQ                # *DTAQ, not keyed, MAXLEN at least 26 + the longest record
 *   replyQueue: RPY                  # *DTAQ keyed on 16 bytes
 * programs:                          # one per operation
 *   create-order:
 *     program: ORDCRT                # CICS program (8) or IBM i program (10)
 *     direction: write               # write (commit) or read (read by ID)
 *     request: |                     # the copybook of the record sent (COMMAREA or parameter)
 *       01 ORDER-COMMAREA. ...
 *     reply: |                       # the copybook of the record answered; default: request
 *     keyField: ORD-REF              # a write's idempotency key goes here; the program must find
 *                                    # an order it already made with it
 *     idField: CUST-NO               # a read's ID goes here
 *     status: { field: RETURN-CODE, ok: ["00"], message: RETURN-MSG, notFound: ["04"] }
 * </pre>
 */
public record MainframeConfig(String transport, String encoding, int timeoutSeconds, Map<String, String> mq, Map<String, String> dtaq,
        Map<String, Program> programs) {

    /** One program an operation calls. */
    public record Program(String program, boolean write, Copybook request, Copybook reply, String keyField, String idField,
            String statusField, List<String> ok, List<String> notFound, String messageField) {}

    public static MainframeConfig from(EndpointConfig e) throws ConnectorException.Invalid {
        JsonNode c = e.config();
        String transport = c.path("transport").asText("");
        if (!List.of("mq", "dtaq", "fake").contains(transport)) {
            throw new ConnectorException.Invalid("transport must be mq (z/OS through IBM MQ) or dtaq (IBM i data queues)");
        }
        String enc = c.path("encoding").asText("IBM037");
        int timeout = c.path("timeoutSeconds").asInt(30);
        if (timeout < 1 || timeout > 600) {
            throw new ConnectorException.Invalid("timeoutSeconds must be between 1 and 600");
        }
        Map<String, String> mq = strings(c.path("mq")), dtaq = strings(c.path("dtaq"));
        if (transport.equals("mq")) {
            require(mq, "mq", "host", "channel", "queueManager", "requestQueue", "replyQueue");
        }
        if (transport.equals("dtaq")) {
            require(dtaq, "dtaq", "system", "library", "requestQueue", "replyQueue");
            for (String k : List.of("library", "requestQueue", "replyQueue")) {
                if (!dtaq.get(k).matches("[A-Z#$@][A-Z0-9#$@_]{0,9}")) {
                    throw new ConnectorException.Invalid("dtaq." + k + " must be an IBM i object name (up to 10 characters, upper case)");
                }
            }
        }
        Map<String, Program> programs = new LinkedHashMap<>();
        for (var p : c.path("programs").properties()) {
            String op = p.getKey();
            JsonNode pc = p.getValue();
            String name = pc.path("program").asText("");
            int max = transport.equals("dtaq") ? 10 : 8;
            if (!name.matches("[A-Z#$@][A-Z0-9#$@]{0," + (max - 1) + "}")) {
                throw new ConnectorException.Invalid("programs." + op + ".program must be a program name (up to " + max + " characters, upper case)");
            }
            String dir = pc.path("direction").asText("write");
            if (!dir.equals("write") && !dir.equals("read")) {
                throw new ConnectorException.Invalid("programs." + op + ".direction must be write or read");
            }
            Copybook req = copybook(pc.path("request"), enc, op + ".request");
            Copybook rep = pc.hasNonNull("reply") ? copybook(pc.path("reply"), enc, op + ".reply") : req;
            JsonNode st = pc.path("status");
            List<String> ok = list(st.path("ok")), nf = list(st.path("notFound"));
            String key = pc.path("keyField").asText(""), id = pc.path("idField").asText("");
            if (dir.equals("read") && id.isEmpty()) {
                throw new ConnectorException.Invalid("programs." + op + ": a read needs idField, the field its ID goes in");
            }
            String where = "programs." + op;
            if (transport.equals("dtaq") && rep.length() > req.length()) {
                throw new ConnectorException.Invalid(where + ": the reply (" + rep.length() + " bytes) is longer than the request ("
                        + req.length() + "): on IBM i the program answers in its parameter, so pad the request's copybook to the reply's length");
            }
            if (!key.isEmpty() && (req.field(key) == null || req.field(key).kind() != Copybook.Kind.TEXT)) {
                throw new ConnectorException.Invalid(where + ".keyField: " + key + " must be a text field (PIC X) at the request's top level: the idempotency key goes there");
            }
            if (!key.isEmpty() && req.field(key).length() < 12) {
                throw new ConnectorException.Invalid(where + ".keyField: " + key + " holds " + req.field(key).length() + " characters; a key needs at least 12");
            }
            if (!id.isEmpty() && req.field(id) == null) {
                throw new ConnectorException.Invalid(where + ".idField: " + id + " is not a field at the request's top level");
            }
            for (String f : new String[] {st.path("field").asText(""), st.path("message").asText("")}) {
                if (!f.isEmpty() && rep.field(f) == null) {
                    throw new ConnectorException.Invalid(where + ".status: " + f + " is not a field at the reply's top level");
                }
            }
            programs.put(op, new Program(name, dir.equals("write"), req, rep, key, id, st.path("field").asText(""), ok, nf,
                    st.path("message").asText("")));
        }
        if (programs.isEmpty()) {
            throw new ConnectorException.Invalid("programs: name at least one, the operations this endpoint offers");
        }
        return new MainframeConfig(transport, enc, timeout, mq, dtaq, programs);
    }

    private static Copybook copybook(JsonNode n, String enc, String where) throws ConnectorException.Invalid {
        if (!n.isTextual() || n.asText().isBlank()) {
            throw new ConnectorException.Invalid("programs." + where + " must be a copybook's text");
        }
        try {
            return Copybook.parse(n.asText(), enc);
        } catch (ConnectorException.Invalid e) {
            throw new ConnectorException.Invalid("programs." + where + ": " + e.getMessage());
        }
    }

    private static Map<String, String> strings(JsonNode n) {
        Map<String, String> out = new LinkedHashMap<>();
        for (var f : n.properties()) {
            out.put(f.getKey(), f.getValue().asText());
        }
        return out;
    }

    private static List<String> list(JsonNode n) {
        List<String> out = new java.util.ArrayList<>();
        n.forEach(v -> out.add(v.asText()));
        return out;
    }

    private static void require(Map<String, String> m, String where, String... keys) throws ConnectorException.Invalid {
        for (String k : keys) {
            if (m.getOrDefault(k, "").isBlank()) {
                throw new ConnectorException.Invalid(where + "." + k + " is required");
            }
        }
    }
}
