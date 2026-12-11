package dev.turgon.connector.mainframe.fake;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ObjectNode;
import com.ibm.as400.access.Queues;
import dev.turgon.connector.mainframe.Copybook;
import dev.turgon.connector.mainframe.DataQueueProvider;
import dev.turgon.connector.mainframe.MainframeConnector;
import dev.turgon.connector.sdk.ConnectorException;
import dev.turgon.connector.sdk.Endpoint;
import dev.turgon.connector.sdk.EndpointConfig;
import java.nio.charset.Charset;
import java.time.Instant;
import java.util.Arrays;
import java.util.HashMap;
import java.util.Map;
import java.util.function.UnaryOperator;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;

/**
 * The dtaq transport, end to end over in-memory data queues (stand-ins for
 * IBM Toolbox for Java) with the dispatcher's rules: the request's layout,
 * the reply under its key, a request past its deadline dropped, and a
 * failed call answered as TURGONERR.
 */
class DataQueueDispatcherTest {
    static final ObjectMapper JSON = new ObjectMapper();
    static final Charset CS = Charset.forName("IBM280");
    static final String ORDCRT = """
            01 ORDCRT-PARM.
               05 ORD-REF PIC X(20).
               05 CUST-NO PIC 9(8).
               05 ORD-DATE PIC 9(8).
               05 LINE-COUNT PIC S9(4) COMP.
               05 ORD-LINE OCCURS 10 TIMES.
                  10 ITEM-NO PIC X(10).
                  10 QTY PIC S9(5)V9(3) COMP-3.
                  10 PRICE PIC S9(7)V99 COMP-3.
               05 ORDER-NO PIC X(10).
               05 ORD-TOTAL PIC S9(9)V99 COMP-3.
               05 RETURN-CODE PIC XX.
               05 RETURN-MSG PIC X(60).
            """;
    static final String REQ = "/QSYS.LIB/TURGON.LIB/REQ.DTAQ";
    static final String RPY = "/QSYS.LIB/TURGON.LIB/RPY.DTAQ";

    Endpoint bind(int timeoutSeconds) throws Exception {
        ObjectNode cfg = JSON.createObjectNode().put("transport", "dtaq").put("encoding", "IBM280").put("timeoutSeconds", timeoutSeconds);
        cfg.putObject("dtaq").put("system", "ibmi1").put("library", "TURGON").put("requestQueue", "REQ").put("replyQueue", "RPY");
        ObjectNode st = JSON.createObjectNode().put("field", "RETURN-CODE").put("message", "RETURN-MSG");
        st.putArray("ok").add("00");
        cfg.putObject("programs").putObject("create-order").put("program", "ORDCRT").put("request", ORDCRT).put("keyField", "ORD-REF").set("status", st);
        return new MainframeConnector().bind(new EndpointConfig("ibmi-erp", "mainframe", "0.1.0", cfg, "TURGON:pw", Map.of()));
    }

    /** ORDCRT on the fake mainframe, as the IBM i program: bytes in, bytes out. */
    static UnaryOperator<byte[]> ordcrt() throws Exception {
        Copybook cb = Copybook.parse(ORDCRT, "IBM280");
        return rec -> {
            try {
                ObjectNode doc = cb.decode(rec);
                FakeMainframe.SHARED.run("ORDCRT", doc);
                return cb.encode(doc);
            } catch (ConnectorException.Invalid e) {
                throw new IllegalStateException(e);
            }
        };
    }

    static final String ORDER = """
            {"CUST-NO": 1000, "ORD-DATE": 20261210, "LINE-COUNT": 1, "ORD-LINE": [{"ITEM-NO": "A100", "QTY": 2, "PRICE": "90.00"}]}""";

    @BeforeEach
    void reset() {
        Queues.reset();
        FakeMainframe.SHARED.reset();
    }

    @Test
    void callsTheProgramThroughTheQueues() throws Exception {
        Map<String, UnaryOperator<byte[]>> programs = new HashMap<>(Map.of("ORDCRT", ordcrt()));
        try (ReferenceDispatcher d = new ReferenceDispatcher(REQ, RPY, CS, programs); Endpoint e = bind(5)) {
            JsonNode res = e.commit("create-order", "MG-1001", JSON.readTree(ORDER));
            assertEquals("ORD0000001", res.path("ORDER-NO").asText());
            assertEquals(0, res.path("ORD-TOTAL").decimalValue().compareTo(new java.math.BigDecimal("180.00")));
            // The retry, same key: the program finds its order.
            assertEquals("ORD0000001", e.commit("create-order", "MG-1001", JSON.readTree(ORDER)).path("ORDER-NO").asText());
            assertEquals(1, FakeMainframe.SHARED.orders().size());
        }
    }

    @Test
    void aFailedCallIsRetriedNotRefused() throws Exception {
        UnaryOperator<byte[]> crash = rec -> {
            throw new IllegalStateException("MCH1202 (status 00907)");
        };
        try (ReferenceDispatcher d = new ReferenceDispatcher(REQ, RPY, CS, Map.of("ORDCRT", crash)); Endpoint e = bind(5)) {
            var err = assertThrows(java.io.IOException.class, () -> e.commit("create-order", "MG-1002", JSON.readTree(ORDER)));
            assertTrue(err.getMessage().contains("ORDCRT ended in MCH1202"), err.getMessage());
        }
    }

    @Test
    void aMissingProgramIsRefusedNotRetried() throws Exception {
        try (ReferenceDispatcher d = new ReferenceDispatcher(REQ, RPY, CS, Map.of()); Endpoint e = bind(5)) {
            var err = assertThrows(ConnectorException.Rejected.class, () -> e.commit("create-order", "MG-1004", JSON.readTree(ORDER)));
            assertTrue(err.getMessage().contains("CPD0170"), err.getMessage());
        }
    }

    @Test
    void requestsLayOutKeyProgramDeadlineRecord() throws Exception {
        // No dispatcher: the request stays on the queue, and the call times out.
        try (Endpoint e = bind(1)) {
            Instant before = Instant.now();
            assertThrows(java.io.IOException.class, () -> e.commit("create-order", "MG-1003", JSON.readTree(ORDER)));
            byte[] entry = Queues.fifo(REQ).poll();
            assertEquals(DataQueueProvider.HEADER + Copybook.parse(ORDCRT, "IBM280").length(), entry.length);
            assertEquals("ORDCRT    ", new String(entry, 16, 10, CS));
            Instant due = DataQueueProvider.DEADLINE.parse(new String(entry, 26, 14, CS), Instant::from);
            assertTrue(!due.isBefore(before.plusSeconds(1).minusMillis(1000)) && !due.isAfter(Instant.now().plusSeconds(1)), due.toString());
            assertTrue(new String(entry, 40, 20, CS).startsWith("MG-1003"));
            // The dispatcher, started late, drops it: past its deadline.
            Queues.fifo(REQ).add(entry);
            Thread.sleep(1100);
            Map<String, UnaryOperator<byte[]>> programs = Map.of("ORDCRT", ordcrt());
            try (ReferenceDispatcher d = new ReferenceDispatcher(REQ, RPY, CS, programs)) {
                Thread.sleep(300);
            }
            assertTrue(FakeMainframe.SHARED.orders().isEmpty());
            assertTrue(Arrays.stream(Queues.KEYED.getOrDefault(RPY, Map.of()).values().toArray()).allMatch(q -> ((java.util.Queue<?>) q).isEmpty()));
        }
    }
}
