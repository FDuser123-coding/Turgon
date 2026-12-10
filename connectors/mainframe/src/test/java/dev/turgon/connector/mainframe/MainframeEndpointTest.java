package dev.turgon.connector.mainframe;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ObjectNode;
import dev.turgon.connector.mainframe.fake.FakeMainframe;
import dev.turgon.connector.sdk.ConnectorException;
import dev.turgon.connector.sdk.Endpoint;
import dev.turgon.connector.sdk.EndpointConfig;
import java.util.Map;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;

class MainframeEndpointTest {
    static final ObjectMapper JSON = new ObjectMapper();
    static final String ORDCRT = """
            01 ORDCRT-COMMAREA.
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
    static final String ORDCAN = "01 C. 05 ORDER-NO PIC X(10). 05 RETURN-CODE PIC XX. 05 RETURN-MSG PIC X(60).";
    static final String CUSTINQ = "01 Q. 05 CUST-NO PIC 9(8). 05 CUST-NAME PIC X(40). 05 CREDIT-LIMIT PIC S9(9)V99 COMP-3. 05 BLOCKED PIC X. 05 RETURN-CODE PIC XX. 05 RETURN-MSG PIC X(60).";

    static Endpoint bind(String transport) throws Exception {
        ObjectNode cfg = JSON.createObjectNode().put("transport", transport).put("encoding", "IBM037");
        cfg.putObject("mq").put("host", "mvs1").put("channel", "C").put("queueManager", "QM01").put("requestQueue", "R").put("replyQueue", "P");
        ObjectNode ps = cfg.putObject("programs");
        ObjectNode st = JSON.createObjectNode().put("field", "RETURN-CODE").put("message", "RETURN-MSG");
        st.putArray("ok").add("00");
        st.putArray("notFound").add("04");
        ps.putObject("create-order").put("program", "ORDCRT").put("request", ORDCRT).put("keyField", "ORD-REF").set("status", st);
        ps.putObject("cancel-order").put("program", "ORDCAN").put("request", ORDCAN).set("status", st);
        ps.putObject("get-customer").put("program", "CUSTINQ").put("direction", "read").put("idField", "CUST-NO").put("request", CUSTINQ).set("status", st);
        return new MainframeConnector().bind(new EndpointConfig("zos-cics", "mainframe", "0.1.0", cfg, "TURGON:pw", Map.of()));
    }

    static final String ORDER = """
            {"CUST-NO": 1000, "ORD-DATE": 20261210, "LINE-COUNT": 2,
             "ORD-LINE": [{"ITEM-NO": "A100", "QTY": 2, "PRICE": "90.00"}, {"ITEM-NO": "A200", "QTY": 1}]}""";

    @BeforeEach
    void reset() {
        FakeMainframe.SHARED.reset();
    }

    @Test
    void callsProgramsWithCopybookRecords() throws Exception {
        try (Endpoint e = bind("fake")) {
            assertTrue(e.check().stream().allMatch(c -> c.ok()), e.check().toString());
            JsonNode preview = e.simulate("create-order", JSON.readTree(ORDER));
            assertEquals(316, preview.path("bytes").asInt());
            assertEquals("90.00", preview.path("record").path("ORD-LINE").get(0).path("PRICE").decimalValue().toPlainString());
            assertTrue(FakeMainframe.SHARED.calls.isEmpty(), "the dry run calls nothing");

            JsonNode res = e.commit("create-order", "SH-1001", JSON.readTree(ORDER));
            assertEquals("ORD0000001", res.path("ORDER-NO").asText());
            assertEquals("415.00", res.path("ORD-TOTAL").decimalValue().toPlainString());
            assertEquals("SH-1001", FakeMainframe.SHARED.orders().get("ORD0000001").reference());
            // A retry: the program finds the order by ORD-REF.
            assertEquals("ORD0000001", e.commit("create-order", "SH-1001", JSON.readTree(ORDER)).path("ORDER-NO").asText());
            assertEquals(1, FakeMainframe.SHARED.orders().size());

            var refused = assertThrows(ConnectorException.Rejected.class, () -> e.commit("create-order", "SH-1002", JSON.readTree(ORDER.replace("1000", "3000"))));
            assertTrue(refused.getMessage().contains("ORDCRT answered RETURN-CODE 12: CUSTOMER 3000 NOT FOUND"), refused.getMessage());

            // The undo is given the create's result: ORDER-NO is in it.
            e.commit("cancel-order", "SH-1001#compensate", res);
            assertTrue(FakeMainframe.SHARED.orders().isEmpty());
            assertThrows(ConnectorException.NotFound.class, () -> e.commit("cancel-order", "SH-1001#compensate", res));

            assertEquals("LOVELACE GMBH", e.read("get-customer", "1000").path("CUST-NAME").asText());
            assertThrows(ConnectorException.NotFound.class, () -> e.read("get-customer", "9999"));
            assertThrows(ConnectorException.Invalid.class, () -> e.commit("create-order", "SH-1003", JSON.readTree("{\"CUST-NO\": \"ACME\"}")));
            // A key longer than ORD-REF is cut with a hash of the whole: the
            // same key finds its order again, another key makes another.
            JsonNode a = e.commit("create-order", "s4-sales-order-5000124~2", JSON.readTree(ORDER));
            JsonNode again = e.commit("create-order", "s4-sales-order-5000124~2", JSON.readTree(ORDER));
            JsonNode b = e.commit("create-order", "s4-sales-order-5000124~3", JSON.readTree(ORDER));
            assertEquals(a.path("ORDER-NO").asText(), again.path("ORDER-NO").asText());
            assertTrue(!a.path("ORDER-NO").asText().equals(b.path("ORDER-NO").asText()));
            assertEquals(20, MainframeEndpoint.fit("s4-sales-order-5000124~2", 20).length());
        }
    }

    @Test
    void withoutIbmsLibrariesTheCheckSaysWhatToMount() throws Exception {
        try (Endpoint e = bind("mq")) {
            var c = e.check().getFirst();
            assertFalse(c.ok());
            assertTrue(c.fix().contains("IBM MQ classes"), c.fix());
            assertThrows(ConnectorException.Invalid.class, () -> e.commit("create-order", "K", JSON.readTree(ORDER)));
        }
        assertThrows(ConnectorException.Invalid.class, () -> bind("sna"));
    }
}
