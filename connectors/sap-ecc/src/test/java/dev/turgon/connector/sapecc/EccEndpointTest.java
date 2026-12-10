package dev.turgon.connector.sapecc;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import dev.turgon.connector.sapecc.fake.FakeEcc;
import dev.turgon.connector.sdk.CheckResult;
import dev.turgon.connector.sdk.ConnectorException;
import dev.turgon.connector.sdk.Endpoint;
import dev.turgon.connector.sdk.EndpointConfig;
import java.io.IOException;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;

class EccEndpointTest {
    static final ObjectMapper JSON = new ObjectMapper();
    static final String ORDER = """
            {"externalId":"006A","customerId":"1000","orderDate":"2026-10-01","currency":"eur",
             "lines":[{"material":"m-7","quantity":2},{"material":"M-8","quantity":"1.5"}]}""";

    Endpoint ecc;
    FakeEcc sap;

    static EndpointConfig config(String json, String secret) throws IOException {
        return new EndpointConfig("sap-ecc", "sap-ecc", "0.5.0", JSON.readTree(json), secret, Map.of());
    }

    @BeforeEach
    void bind() throws Exception {
        FakeEcc.reset();
        ecc = new SapEccConnector().bind(config("{\"rfc\":{\"provider\":\"fake\",\"destination\":{\"ashost\":\"ecc1\",\"client\":\"100\"}}}", "TURGON:pw"));
        sap = FakeEcc.system("ecc1");
    }

    @AfterEach
    void close() throws Exception {
        ecc.close();
    }

    static JsonNode json(String s) throws IOException {
        return JSON.readTree(s);
    }

    @Test
    void simulatesCreatesAndConfirms() throws Exception {
        JsonNode preview = ecc.simulate("create-sales-order", json(ORDER));
        assertTrue(preview.path("testRun").asBoolean());
        assertEquals("0000001000", preview.path("customer").asText());
        assertEquals(2, preview.path("items").asInt());
        assertTrue(sap.orders().isEmpty(), "a test run saves nothing");

        JsonNode created = ecc.commit("create-sales-order", "006A", json(ORDER));
        String number = created.path("salesOrder").asText();
        assertEquals("0000012000", number);
        FakeEcc.Order o = sap.orders().get(number);
        assertEquals("006A", o.purchaseOrder());
        assertEquals("20261001", o.date());
        assertEquals("M-7", o.items().getFirst().get("MATERIAL"));
        assertEquals("1.5", o.items().get(1).get("TARGET_QTY"));
        ecc.confirm("create-sales-order", created);

        // A retried create finds the order by its purchase order number.
        JsonNode again = ecc.commit("create-sales-order", "006A", json(ORDER));
        assertEquals(number, again.path("salesOrder").asText());
        assertTrue(again.path("existing").asBoolean());
        assertEquals(1, sap.orders().size());

        assertThrows(ConnectorException.NotFound.class, () -> ecc.confirm("create-sales-order", json("{\"salesOrder\":\"0000099999\"}")));
    }

    @Test
    void sapRefusalsAreRejections() throws Exception {
        var blocked = assertThrows(ConnectorException.Rejected.class,
                () -> ecc.commit("create-sales-order", "K1", json(ORDER.replace("\"1000\"", "\"1002\""))));
        assertTrue(blocked.getMessage().contains("V1 462"), blocked.getMessage());
        assertThrows(ConnectorException.Rejected.class,
                () -> ecc.simulate("create-sales-order", json(ORDER.replace("m-7", "X-1"))));
        assertTrue(sap.orders().isEmpty());
        assertTrue(sap.calls.contains("BAPI_TRANSACTION_ROLLBACK"));
    }

    @Test
    void invalidPayloads() throws Exception {
        for (String bad : List.of("[]", "{\"lines\":[{\"material\":\"M-7\",\"quantity\":1}]}",
                ORDER.replace("\"1000\"", "\"12345678901\""), ORDER.replace("2026-10-01", "1 Oct"),
                ORDER.replace("\"quantity\":2", "\"quantity\":0"), ORDER.replace("\"quantity\":2", "\"quantity\":\"two\""),
                "{\"customerId\":\"1000\",\"lines\":[]}")) {
            assertThrows(ConnectorException.Invalid.class, () -> ecc.commit("create-sales-order", "K1", json(bad)), bad);
        }
        assertThrows(ConnectorException.Invalid.class, () -> ecc.commit("create-sales-order", "x".repeat(36), json(ORDER)));
        assertThrows(ConnectorException.Invalid.class, () -> ecc.commit("nope", "K1", json(ORDER)));
        assertThrows(ConnectorException.Unsupported.class, () -> ecc.simulate("cancel-sales-order", json("{}")));
    }

    @Test
    void cancelsAsCompensation() throws Exception {
        JsonNode created = ecc.commit("create-sales-order", "K1", json(ORDER));
        JsonNode cancelled = ecc.commit("cancel-sales-order", "K1#compensate", created);
        assertTrue(cancelled.path("deleted").asBoolean());
        assertTrue(sap.orders().isEmpty());
        assertTrue(ecc.commit("cancel-sales-order", "K1#compensate", created).path("alreadyGone").asBoolean());

        JsonNode delivered = ecc.commit("create-sales-order", "K2", json(ORDER));
        sap.deliver(delivered.path("salesOrder").asText());
        var e = assertThrows(ConnectorException.Rejected.class, () -> ecc.commit("cancel-sales-order", "K2#compensate", delivered));
        assertTrue(e.getMessage().contains("subsequent documents"), e.getMessage());
        assertEquals(1, sap.orders().size());
        assertThrows(ConnectorException.Invalid.class, () -> ecc.commit("cancel-sales-order", "K3", json("{}")));
    }

    @Test
    void readsCustomers() throws Exception {
        JsonNode c = ecc.read("get-customer", "1000");
        assertEquals("Ada Lovelace GmbH", c.path("name").asText());
        assertEquals("Berlin", c.path("city").asText());
        assertEquals("0000001000", c.path("id").asText());
        assertThrows(ConnectorException.NotFound.class, () -> ecc.read("get-customer", "4711"));
    }

    @Test
    void connectionFailuresAreTransient() throws Exception {
        sap.fail("BAPI_SALESORDER_CREATEFROMDAT2", 1);
        var e = assertThrows(Exception.class, () -> ecc.commit("create-sales-order", "K1", json(ORDER)));
        assertFalse(e instanceof ConnectorException, e.toString());
        assertTrue(sap.orders().isEmpty());
        assertEquals("0000012000", ecc.commit("create-sales-order", "K1", json(ORDER)).path("salesOrder").asText());
    }

    @Test
    void checksTheSystem() throws Exception {
        List<CheckResult> checks = ecc.check();
        assertTrue(checks.stream().allMatch(CheckResult::ok), checks.toString());
        assertEquals("fake ECC (not a real SAP system): RFC_PING answered", checks.getFirst().detail());
        assertTrue(checks.stream().anyMatch(c -> c.name().equals("BAPI_SALESORDER_CREATEFROMDAT2")));

        try (Endpoint locked = new SapEccConnector().bind(config("{\"rfc\":{\"provider\":\"fake\"}}", "locked:pw"))) {
            List<CheckResult> bad = locked.check();
            assertFalse(bad.getFirst().ok());
            assertTrue(bad.getFirst().fix().contains("RFC user"));
        }
    }

    static JsonNode object(JsonNode cat, String name) {
        for (JsonNode o : cat.path("objects")) {
            if (o.path("name").asText().equals(name)) {
                return o;
            }
        }
        return null;
    }

    static JsonNode field(JsonNode o, String name) {
        for (JsonNode f : o.path("fields")) {
            if (f.path("name").asText().equals(name)) {
                return f;
            }
        }
        return null;
    }

    @Test
    void discoversInterfacesStructuresAndIdocs() throws Exception {
        JsonNode cat = ecc.discover(List.of("IDOC:ORDERS05", "STRUCTURE:BAPIRET2", "FUNCTION:BAPI_SALESORDER_GETSTATUS"));
        JsonNode create = object(cat, "BAPI_SALESORDER_CREATEFROMDAT2");
        assertEquals("function", create.path("kind").asText());
        assertEquals("BAPISDHD1", field(create, "ORDER_HEADER_IN").path("type").asText());
        assertTrue(field(create, "ORDER_HEADER_IN").path("required").asBoolean());
        assertFalse(field(create, "TESTRUN").path("required").asBoolean(), "optional");
        assertTrue(field(create, "SALESDOCUMENT").path("readOnly").asBoolean(), "an export");
        assertTrue(object(cat, "BAPI_SALESORDER_GETSTATUS") != null);

        JsonNode header = object(cat, "BAPISDHD1");
        assertEquals("structure", header.path("kind").asText());
        assertEquals(35, field(header, "PURCH_NO_C").path("length").asInt());
        assertEquals("CHAR", field(header, "PURCH_NO_C").path("type").asText());
        assertEquals(null, object(cat, "BAPIRET2"), "a structure the system does not have is left out");

        JsonNode e1edk01 = object(cat, "ORDERS05/E1EDK01");
        assertEquals("idoc-segment", e1edk01.path("kind").asText());
        assertEquals(35, field(e1edk01, "BELNR").path("length").asInt());

        boolean used = false;
        for (JsonNode u : cat.path("uses")) {
            used |= u.path("object").asText().equals("BAPISDHD1") && u.path("field").asText().equals("PURCH_NO_C")
                    && u.path("by").asText().equals("operation create-sales-order") && u.path("creates").asBoolean();
        }
        assertTrue(used, cat.path("uses").toString());

        // Someone shortens the field in SE11: the next discovery sees it.
        sap.structures.get("BAPISDHD1").put("PURCH_NO_C", new Object[] {"CHAR", 20, "Customer purchase order number"});
        assertEquals(20, field(object(ecc.discover(List.of()), "BAPISDHD1"), "PURCH_NO_C").path("length").asInt());

        assertThrows(Exception.class, () -> ecc.discover(List.of("FUNCTION:Z_NOPE")));
    }

    @Test
    void configuration() throws Exception {
        EccConfig c = EccConfig.from(config("""
                {"rfc":{"destination":{"ashost":"ecc","sysnr":"00","jco.client.lang":"DE"}},
                 "salesArea":{"salesOrg":"2000","distributionChannel":"20","division":"01"},"orderType":"OR","partnerRole":"SP"}""",
                "{\"user\":\"TURGON\",\"passwd\":\"s3cret\",\"client\":\"200\"}"), 0);
        assertEquals("ecc", c.destination().get("jco.client.ashost"));
        assertEquals("DE", c.destination().get("jco.client.lang"));
        assertEquals("s3cret", c.destination().get("jco.client.passwd"));
        assertEquals("200", c.destination().get("jco.client.client"));
        assertEquals("2000", c.salesOrg());
        assertEquals("OR", c.orderType());
        assertFalse(c.toString().contains("s3cret"));
        assertEquals("ecc client 200 as TURGON", c.where());

        assertThrows(ConnectorException.Invalid.class, () -> EccConfig.from(config("{\"rfc\":{\"destination\":{\"passwd\":\"x\"}}}", ""), 0));
        assertThrows(ConnectorException.Invalid.class, () -> EccConfig.from(config("{}", "no-colon"), 0));
        assertThrows(ConnectorException.Invalid.class, () -> EccConfig.from(config("{}", "{broken"), 0));
        assertThrows(ConnectorException.Invalid.class, () -> new SapEccConnector().bind(config("{\"rfc\":{\"provider\":\"nope\"}}", "u:p")));
    }

    @Test
    void creditStatusIsTheDeliveryBlockAndCanBeRestored() throws Exception {
        String doc = ecc.commit("create-sales-order", "PO-CR", json(ORDER)).path("salesOrder").asText();
        // The dry run changes nothing and shows the block before and after.
        JsonNode prev = ecc.simulate("update-sales-order", json("{\"id\": \"" + doc + "\", \"creditStatus\": \"review\"}"));
        assertEquals("", prev.path("current").path("deliveryBlock").asText());
        assertEquals("01", prev.path("proposed").path("deliveryBlock").asText());
        assertEquals("", sap.orders().get(doc).deliveryBlock());

        // A plugin's proposal keys the order by id; the number is ALPHA-padded.
        JsonNode res = ecc.commit("update-sales-order", "K1", json("{\"id\": \"" + Long.parseLong(doc) + "\", \"creditStatus\": \"review\"}"));
        assertEquals("01", sap.orders().get(doc).deliveryBlock());
        assertEquals("", res.path("previous").path("deliveryBlock").asText());
        ecc.confirm("update-sales-order", res);

        // The compensation puts the block back.
        assertTrue(ecc.commit("restore-sales-order", "K1#compensate", res).path("restored").asBoolean());
        assertEquals("", sap.orders().get(doc).deliveryBlock());

        // Approving clears only the credit block: another block is someone else's.
        ecc.commit("update-sales-order", "K2", json("{\"salesOrder\": \"" + doc + "\", \"creditStatus\": \"review\"}"));
        ecc.commit("update-sales-order", "K3", json("{\"salesOrder\": \"" + doc + "\", \"creditStatus\": \"approved\"}"));
        assertEquals("", sap.orders().get(doc).deliveryBlock());
        sap.orders().computeIfPresent(doc, (k, o) -> new FakeEcc.Order(o.number(), o.customer(), o.salesOrg(), o.purchaseOrder(), o.date(),
                o.items(), false, "03"));
        JsonNode kept = ecc.commit("update-sales-order", "K4", json("{\"salesOrder\": \"" + doc + "\", \"creditStatus\": \"approved\"}"));
        assertEquals("03", kept.path("deliveryBlock").asText());
        assertEquals("03", sap.orders().get(doc).deliveryBlock());
        // A block changed since the update is not undone.
        JsonNode rev = ecc.commit("update-sales-order", "K5", json("{\"salesOrder\": \"" + doc + "\", \"creditStatus\": \"review\"}"));
        sap.orders().computeIfPresent(doc, (k, o) -> new FakeEcc.Order(o.number(), o.customer(), o.salesOrg(), o.purchaseOrder(), o.date(),
                o.items(), false, "02"));
        assertFalse(ecc.commit("restore-sales-order", "K5#compensate", rev).path("restored").asBoolean());
        assertEquals("02", sap.orders().get(doc).deliveryBlock());

        assertThrows(ConnectorException.Invalid.class, () -> ecc.commit("update-sales-order", "K6", json("{\"salesOrder\": \"" + doc + "\", \"creditStatus\": \"maybe\"}")));
        assertThrows(ConnectorException.NotFound.class, () -> ecc.commit("update-sales-order", "K7", json("{\"salesOrder\": \"4711\", \"creditStatus\": \"review\"}")));
        sap.deliver(doc);
        // A delivered order's block cannot change.
        assertThrows(ConnectorException.Rejected.class, () -> ecc.commit("update-sales-order", "K8", json("{\"salesOrder\": \"" + doc + "\", \"creditStatus\": \"review\"}")));
    }

    @Test
    void linePricesAreManualConditions() throws Exception {
        String priced = ORDER.replace("{\"material\":\"m-7\",\"quantity\":2}", "{\"material\":\"m-7\",\"quantity\":2,\"price\":\"44.00\"}");
        // Without priceCondition the price is not sent: SAP prices the order.
        String plain = ecc.commit("create-sales-order", "P0", json(priced)).path("salesOrder").asText();
        assertFalse(sap.orders().get(plain).items().getFirst().containsKey("COND_VALUE"));

        try (Endpoint withPrices = new SapEccConnector().bind(config(
                "{\"rfc\":{\"provider\":\"fake\",\"destination\":{\"ashost\":\"ecc1\",\"client\":\"100\"}},\"priceCondition\":\"PR00\"}", "TURGON:pw"))) {
            assertTrue(withPrices.simulate("create-sales-order", json(priced)).path("testRun").asBoolean());
            String number = withPrices.commit("create-sales-order", "P1", json(priced)).path("salesOrder").asText();
            var items = sap.orders().get(number).items();
            assertEquals("44.00", items.getFirst().get("COND_VALUE"));
            assertFalse(items.get(1).containsKey("COND_VALUE"), "a line without a price is priced by SAP");
            assertThrows(ConnectorException.Invalid.class,
                    () -> withPrices.commit("create-sales-order", "P2", json(priced.replace("\"44.00\"", "\"cheap\""))));
        }
        // A condition SAP's pricing procedure does not let users enter is SAP's refusal.
        try (Endpoint wrong = new SapEccConnector().bind(config(
                "{\"rfc\":{\"provider\":\"fake\",\"destination\":{\"ashost\":\"ecc1\",\"client\":\"100\"}},\"priceCondition\":\"ZZ99\"}", "TURGON:pw"))) {
            var refused = assertThrows(ConnectorException.Rejected.class, () -> wrong.simulate("create-sales-order", json(priced)));
            assertTrue(refused.getMessage().contains("V1 502"), refused.getMessage());
        }
        assertThrows(ConnectorException.Invalid.class, () -> new SapEccConnector().bind(config(
                "{\"rfc\":{\"provider\":\"fake\"},\"priceCondition\":\"pr-00\"}", "u:p")));
    }

    @Test
    void quantitiesKeepThreeDecimals() throws Exception {
        assertTrue(ecc.simulate("create-sales-order", json(ORDER.replace("\"1.5\"", "\"1.250\""))).path("testRun").asBoolean());
        var refused = assertThrows(ConnectorException.Invalid.class,
                () -> ecc.simulate("create-sales-order", json(ORDER.replace("\"1.5\"", "\"1.2505\""))));
        assertTrue(refused.getMessage().contains("3 decimals"), refused.getMessage());
    }

    @Test
    void priceConditionsAreDiscovered() throws Exception {
        assertNull(object(ecc.discover(List.of()), "BAPICOND"), "without priceCondition no conditions are filled");
        try (Endpoint withPrices = new SapEccConnector().bind(config(
                "{\"rfc\":{\"provider\":\"fake\",\"destination\":{\"ashost\":\"ecc1\",\"client\":\"100\"}},\"priceCondition\":\"PR00\"}", "TURGON:pw"))) {
            JsonNode cat = withPrices.discover(List.of());
            assertEquals("structure", object(cat, "BAPICOND").path("kind").asText());
            boolean fills = false;
            for (JsonNode u : cat.path("uses")) {
                fills |= (u.path("object").asText() + "-" + u.path("field").asText()).equals("BAPICOND-COND_VALUE") && u.path("creates").asBoolean();
            }
            assertTrue(fills, cat.path("uses").toString());
        }
    }

    @Test
    void dryRunPricesTheOrderWhenAsked() throws Exception {
        // By default the dry run is the BAPI's test run alone: no price.
        assertTrue(ecc.simulate("create-sales-order", json(ORDER)).path("netValue").isMissingNode());
        String cfg = "{\"rfc\":{\"provider\":\"fake\",\"destination\":{\"ashost\":\"ecc1\",\"client\":\"100\"}},\"simulatePricing\":true}";
        try (Endpoint pricing = new SapEccConnector().bind(config(cfg, "TURGON:pw"))) {
            var preview = pricing.simulate("create-sales-order", json(ORDER));
            // 2 x 49.90 + 1.5 x 12.50, as SAP's conditions price them.
            assertEquals("118.55", preview.path("netValue").asText());
            assertEquals("EUR", preview.path("currency").asText());
            assertTrue(preview.path("testRun").asBoolean());
            var refused = assertThrows(ConnectorException.Rejected.class,
                    () -> pricing.simulate("create-sales-order", json(ORDER.replace("\"1000\"", "\"4711\""))));
            assertTrue(refused.getMessage().contains("4711"), refused.getMessage());
            assertTrue(pricing.check().stream().anyMatch(c -> c.name().equals("BAPI_SALESORDER_SIMULATE") && c.ok()));
            // The order's currency goes into the simulation.
            var dollars = pricing.simulate("create-sales-order", json(ORDER.replace("\"eur\"", "\"usd\"")));
            assertEquals("USD", dollars.path("currency").asText());
            assertEquals("118.55", dollars.path("netValue").asText());
            // Priced in another currency than the source's: no amount to compare.
            var francs = pricing.simulate("create-sales-order", json(ORDER.replace("\"eur\"", "\"chf\"")));
            assertEquals("EUR", francs.path("currency").asText());
            assertTrue(francs.path("netValue").isMissingNode(), francs.toString());
            assertTrue(francs.path("pricingNote").asText().contains("CHF"), francs.toString());
        }
        assertFalse(ecc.check().stream().anyMatch(c -> c.name().equals("BAPI_SALESORDER_SIMULATE")));
        assertNull(object(ecc.discover(List.of()), "BAPIITEMEX"), "without simulatePricing the simulation is not used");
        try (Endpoint pricing = new SapEccConnector().bind(config(cfg, "TURGON:pw"))) {
            JsonNode cat = pricing.discover(List.of());
            assertEquals("function", object(cat, "BAPI_SALESORDER_SIMULATE").path("kind").asText());
            assertEquals(23, field(object(cat, "BAPIITEMEX"), "NET_VALUE1").path("length").asInt());
            boolean fills = false, reads = false;
            for (JsonNode u : cat.path("uses")) {
                String at = u.path("object").asText() + "-" + u.path("field").asText();
                fills |= at.equals("BAPIITEMIN-REQ_QTY") && u.path("creates").asBoolean();
                reads |= at.equals("BAPIITEMEX-NET_VALUE1") && !u.path("creates").asBoolean()
                        && u.path("by").asText().equals("operation create-sales-order");
            }
            assertTrue(fills && reads, cat.path("uses").toString());
        }
        // With the source's prices as manual conditions too, the simulation (which takes none)
        // shows SAP's own price as netValue, and manualValue what the order will be worth.
        try (Endpoint both = new SapEccConnector().bind(config(
                "{\"rfc\":{\"provider\":\"fake\",\"destination\":{\"ashost\":\"ecc1\",\"client\":\"100\"}},\"simulatePricing\":true,\"priceCondition\":\"PR00\"}", "TURGON:pw"))) {
            String priced = ORDER.replace("{\"material\":\"m-7\",\"quantity\":2}", "{\"material\":\"m-7\",\"quantity\":2,\"price\":\"44.00\"}");
            var preview = both.simulate("create-sales-order", json(priced));
            assertEquals("118.55", preview.path("netValue").asText(), preview.toString());
            // 2 x 44.00 as the shop sold them, 1.5 x 12.50 as SAP prices the line without a price.
            assertEquals("106.75", preview.path("manualValue").asText(), preview.toString());
            assertTrue(both.simulate("create-sales-order", json(ORDER)).path("manualValue").isMissingNode(), "no prices, no manual value");
            String number = both.commit("create-sales-order", "PB", json(priced)).path("salesOrder").asText();
            assertEquals("44.00", sap.orders().get(number).items().getFirst().get("COND_VALUE"));
        }
    }
}
