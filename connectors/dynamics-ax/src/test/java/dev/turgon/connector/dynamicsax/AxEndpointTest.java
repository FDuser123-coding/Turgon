package dev.turgon.connector.dynamicsax;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import dev.turgon.connector.dynamicsax.fake.FakeAx;
import dev.turgon.connector.sdk.ConnectorException;
import dev.turgon.connector.sdk.Endpoint;
import dev.turgon.connector.sdk.EndpointConfig;
import java.util.Map;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;

class AxEndpointTest {
    static final ObjectMapper JSON = new ObjectMapper();
    static final String ORDER = """
            {"customerAccount": "US-001", "requestedDate": "2026-12-10",
             "lines": [{"item": "D0001", "quantity": 2, "price": "90.00"}, {"item": "D0002", "quantity": 1}]}""";

    FakeAx ax;
    Endpoint e;

    @BeforeEach
    void start() throws Exception {
        ax = new FakeAx(0, "ACME\\turgon", "pw", "USMF");
        e = bind("ACME\\turgon:pw");
    }

    @AfterEach
    void stop() throws Exception {
        e.close();
        ax.close();
    }

    Endpoint bind(String secret) throws Exception {
        String cfg = "{\"url\": \"" + ax.url() + "\", \"company\": \"usmf\"}";
        return new AxConnector().bind(new EndpointConfig("dynamics-ax", "dynamics-ax", AxConnector.VERSION, JSON.readTree(cfg), secret, Map.of()));
    }

    @Test
    void createsFindsAgainAndDeletes() throws Exception {
        assertTrue(e.check().getFirst().ok(), e.check().toString());
        JsonNode preview = e.simulate("create-sales-order", JSON.readTree(ORDER));
        assertFalse(preview.has("netValue"), "a line without a price: AX prices it, so no total");
        JsonNode created = e.commit("create-sales-order", "SHOPIFY-1001", JSON.readTree(ORDER));
        assertEquals("SO-000001", created.path("salesId").asText());
        e.confirm("create-sales-order", created);
        FakeAx.Order o = ax.orders().get("SO-000001");
        assertEquals("SHOPIFY-1001", o.purchaseOrder());
        assertEquals("90.00", o.lines().getFirst().get("SalesPrice"));
        assertEquals("235.00", o.lines().get(1).get("SalesPrice"));

        // A retry finds the order by its purchase order number.
        JsonNode again = e.commit("create-sales-order", "SHOPIFY-1001", JSON.readTree(ORDER));
        assertTrue(again.path("existing").asBoolean());
        assertEquals(1, ax.orders().size());

        e.commit("delete-sales-order", "SHOPIFY-1001#compensate", created);
        assertTrue(ax.orders().isEmpty());
        assertThrows(ConnectorException.NotFound.class, () -> e.confirm("create-sales-order", created));
    }

    @Test
    void refusalsAndBadInput() throws Exception {
        var refused = assertThrows(ConnectorException.Rejected.class,
                () -> e.commit("create-sales-order", "K1", JSON.readTree(ORDER.replace("US-001", "US-999"))));
        assertTrue(refused.getMessage().contains("Customer account US-999 does not exist"), refused.getMessage());
        assertThrows(ConnectorException.Invalid.class, () -> e.commit("create-sales-order", "K2", JSON.readTree("{\"customerAccount\": \"US-001\", \"lines\": []}")));
        // A long key, or one with query operators, fits PurchOrderFormNum by
        // its hash: the same key finds its order again.
        String a = e.commit("create-sales-order", "s4-sales-order-5000124~2", JSON.readTree(ORDER)).path("salesId").asText();
        assertEquals(a, e.commit("create-sales-order", "s4-sales-order-5000124~2", JSON.readTree(ORDER)).path("salesId").asText());
        assertNotEquals(a, e.commit("create-sales-order", "s4-sales-order-5000124~3", JSON.readTree(ORDER)).path("salesId").asText());
        assertEquals("K-1", AxEndpoint.purchaseOrder("K-1"));
        // Keys that always worked go in as they are: orders made before are found.
        assertEquals("SH-1001~2", AxEndpoint.purchaseOrder("SH-1001~2"));
        assertEquals("PO.4471", AxEndpoint.purchaseOrder("PO.4471"));
        // Query operators anywhere are hashed away.
        for (String k : new String[] {"A*B", "*AB", "A..B", "A,B", "!AB", "A\n*", "x\n..y", "(1==1)", "A\tB"}) {
            assertTrue(AxEndpoint.purchaseOrder(k).matches("[A-Za-z0-9_-]{1,20}"), k);
        }
        // Deleting an order already gone (a retried undo) succeeds.
        e.commit("delete-sales-order", "a#compensate", JSON.createObjectNode().put("salesId", a));
        e.commit("delete-sales-order", "a#compensate", JSON.createObjectNode().put("salesId", a));
        // An item that is no item number is refused before AX sees it, and
        // a key with markup goes in as its safe characters and a hash.
        assertThrows(ConnectorException.Invalid.class,
                () -> e.commit("create-sales-order", "K3", JSON.readTree(ORDER.replace("D0002", "D0002</ItemId><ItemId>D0001"))));
        JsonNode odd = e.commit("create-sales-order", "A<b>&</b>", JSON.readTree(ORDER));
        assertEquals(AxEndpoint.purchaseOrder("A<b>&</b>"), ax.orders().get(odd.path("salesId").asText()).purchaseOrder());
        assertTrue(AxEndpoint.purchaseOrder("A<b>&</b>").startsWith("A-b----b--"));
        try (Endpoint wrong = bind("ACME\\turgon:nope")) {
            assertThrows(ConnectorException.Unauthenticated.class, () -> wrong.commit("create-sales-order", "K4", JSON.readTree(ORDER)));
            assertFalse(wrong.check().getFirst().ok());
        }
        assertThrows(ConnectorException.Invalid.class, () -> new AxConnector().bind(new EndpointConfig("dynamics-ax", "dynamics-ax", "0.1.0",
                JSON.readTree("{\"url\": \"ftp://x\", \"company\": \"USMF\"}"), "a:b", Map.of())));
    }
}
