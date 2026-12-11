package dev.turgon.connector.dynamicsax;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ArrayNode;
import com.fasterxml.jackson.databind.node.ObjectNode;
import dev.turgon.connector.sdk.CheckResult;
import dev.turgon.connector.sdk.ConnectorException;
import dev.turgon.connector.sdk.Endpoint;
import java.io.IOException;
import java.math.BigDecimal;
import java.util.List;
import org.w3c.dom.Document;
import org.w3c.dom.Element;

/**
 * AX 2012's SalesOrderService through an AIF HTTP port.
 *
 * <ul>
 *   <li><b>create-sales-order</b> takes {@code {customerAccount, requestedDate,
 *       lines: [{item, quantity, price?}]}} and creates a SalesTable with its
 *       SalesLines. The idempotency key goes into PurchOrderFormNum (the
 *       customer's purchase order); a retry finds the order by it with
 *       {@code find} first. It answers {@code {salesId, id}}.
 *   <li><b>delete-sales-order</b> takes that result and deletes the order
 *       (the saga's undo).
 * </ul>
 *
 * AIF has no test run: the dry run checks the document and whether an
 * order with the key exists, and previews what would be sent.
 */
final class AxEndpoint implements Endpoint {
    private static final ObjectMapper JSON = new ObjectMapper();

    private final AxConfig cfg;
    private final AifClient aif;

    AxEndpoint(AxConfig cfg, AifClient aif) {
        this.cfg = cfg;
        this.aif = aif;
    }

    record Line(String item, BigDecimal quantity, BigDecimal price) {}

    record Order(String customer, String requestedDate, List<Line> lines) {}

    static Order order(JsonNode p) throws ConnectorException.Invalid {
        String cust = p.path("customerAccount").asText("");
        if (!cust.matches("[A-Za-z0-9_\\-]{1,20}")) {
            throw new ConnectorException.Invalid("customerAccount is required: the AX customer account (up to 20 characters)");
        }
        String date = p.path("requestedDate").asText("");
        if (!date.isEmpty() && !date.matches("\\d{4}-\\d{2}-\\d{2}")) {
            throw new ConnectorException.Invalid("requestedDate must be a date, 2026-12-10");
        }
        JsonNode ls = p.path("lines");
        if (!ls.isArray() || ls.isEmpty()) {
            throw new ConnectorException.Invalid("lines must list at least one line");
        }
        var lines = new java.util.ArrayList<Line>();
        for (int i = 0; i < ls.size(); i++) {
            JsonNode l = ls.get(i);
            String item = l.path("item").asText("");
            if (!item.matches("[A-Za-z0-9_\\-.]{1,20}")) {
                throw new ConnectorException.Invalid("lines[" + i + "].item must be an AX item number");
            }
            BigDecimal qty, price = null;
            try {
                qty = new BigDecimal(l.path("quantity").asText(""));
                if (l.hasNonNull("price")) {
                    price = new BigDecimal(l.path("price").asText());
                }
            } catch (NumberFormatException e) {
                throw new ConnectorException.Invalid("lines[" + i + "]: quantity and price must be numbers");
            }
            if (qty.signum() <= 0 || (price != null && price.signum() < 0)) {
                throw new ConnectorException.Invalid("lines[" + i + "]: the quantity must be positive and the price not negative");
            }
            lines.add(new Line(item, qty, price));
        }
        return new Order(cust, date, lines);
    }

    /**
     * What AX's query ranges read as operators or expressions: wildcards,
     * ranges, lists, negation, comparisons, quotes, expressions in
     * parentheses, and line breaks. ("~", which a regenerated key ends
     * with, is none of them.)
     */
    static final java.util.regex.Pattern QUERY_OPERATORS = java.util.regex.Pattern.compile("[*?!,<>\"'\\\\()\\r\\n\\t]|\\.\\.");

    /**
     * The purchase order number for a key: the key itself when it is at
     * most 20 characters with none of {@link #QUERY_OPERATORS}, as it always
     * went in. Otherwise (a longer key, or one with an operator)
     * its safe characters cut short, then a hash of the whole key, so the
     * same key always finds its order and different keys stay apart.
     */
    static String purchaseOrder(String key) throws ConnectorException.Invalid {
        if (key == null || key.isEmpty()) {
            throw new ConnectorException.Invalid("the write has no idempotency key: it goes into PurchOrderFormNum");
        }
        // A key of at most 20 characters without query operators goes in
        // as it is, as it always did: an order made before keeps being found.
        if (key.length() <= 20 && !QUERY_OPERATORS.matcher(key).find() && !key.isBlank()) {
            return key;
        }
        try {
            byte[] h = java.security.MessageDigest.getInstance("SHA-256").digest(key.getBytes(java.nio.charset.StandardCharsets.UTF_8));
            String hash = java.util.HexFormat.of().formatHex(h, 0, 5);
            String safe = key.replaceAll("[^A-Za-z0-9_\\-]", "-");
            return safe.substring(0, Math.min(safe.length(), 20 - hash.length() - 1)) + "-" + hash;
        } catch (java.security.NoSuchAlgorithmException e) {
            throw new IllegalStateException(e);
        }
    }

    /** The SalesId of the order made for this purchase order number, or null. */
    String find(String po) throws Exception {
        return findBy("PurchOrderFormNum", po);
    }

    /** The SalesId of the order whose SalesTable field equals the value, or null. */
    String findBy(String fieldName, String value) throws Exception {
        Document d = Soap.builder().newDocument();
        Element body = Soap.envelope(d, cfg.company());
        Element req = Soap.child(body, Soap.SERVICES, "SalesOrderServiceFindRequest");
        Element crit = Soap.child(req, Soap.CRITERIA, "QueryCriteria");
        Element el = Soap.child(crit, Soap.CRITERIA, "CriteriaElement");
        Soap.text(el, Soap.CRITERIA, "DataSourceName", "SalesTable");
        Soap.text(el, Soap.CRITERIA, "FieldName", fieldName);
        Soap.text(el, Soap.CRITERIA, "Operator", "Equal");
        Soap.text(el, Soap.CRITERIA, "Value1", value);
        Document reply = aif.call("find", d);
        String id = Soap.textOf(reply, "SalesId");
        return id.isEmpty() ? null : id;
    }

    Document createRequest(Order o, String po) throws Exception {
        Document d = Soap.builder().newDocument();
        Element body = Soap.envelope(d, cfg.company());
        Element req = Soap.child(body, Soap.SERVICES, "SalesOrderServiceCreateRequest");
        Element doc = Soap.child(req, Soap.SALES_ORDER, "SalesOrder");
        Element table = Soap.child(doc, Soap.SALES_ORDER, "SalesTable");
        table.setAttribute("class", "entity");
        Soap.text(table, Soap.SALES_ORDER, "CustAccount", o.customer());
        Soap.text(table, Soap.SALES_ORDER, "PurchOrderFormNum", po);
        if (!o.requestedDate().isEmpty()) {
            Soap.text(table, Soap.SALES_ORDER, "ReceiptDateRequested", o.requestedDate());
        }
        for (Line l : o.lines()) {
            Element line = Soap.child(table, Soap.SALES_ORDER, "SalesLine");
            line.setAttribute("class", "entity");
            Soap.text(line, Soap.SALES_ORDER, "ItemId", l.item());
            Soap.text(line, Soap.SALES_ORDER, "SalesQty", l.quantity().toPlainString());
            Soap.text(line, Soap.SALES_ORDER, "SalesUnit", cfg.salesUnit());
            if (l.price() != null) {
                Soap.text(line, Soap.SALES_ORDER, "SalesPrice", l.price().toPlainString());
            }
        }
        return d;
    }

    @Override
    public JsonNode simulate(String operation, JsonNode payload) throws Exception {
        if (!operation.equals("create-sales-order")) {
            throw new ConnectorException.Unsupported("simulate " + operation);
        }
        Order o = order(payload);
        ObjectNode out = JSON.createObjectNode();
        out.put("company", cfg.company()).put("customerAccount", o.customer()).put("testRun", false)
                .put("note", "AIF has no test run: the document is checked here and sent on commit");
        ArrayNode ls = out.putArray("lines");
        BigDecimal total = BigDecimal.ZERO;
        boolean priced = true;
        for (Line l : o.lines()) {
            ObjectNode n = ls.addObject().put("item", l.item()).put("quantity", l.quantity().toPlainString());
            if (l.price() != null) {
                n.put("price", l.price().toPlainString());
                total = total.add(l.price().multiply(l.quantity()));
            } else {
                priced = false;
            }
        }
        if (priced) {
            out.put("netValue", total.toPlainString());
        }
        return out;
    }

    @Override
    public JsonNode commit(String operation, String idempotencyKey, JsonNode payload) throws Exception {
        switch (operation) {
            case "create-sales-order" -> {
                Order o = order(payload);
                String po = purchaseOrder(idempotencyKey);
                String existing = find(po);
                if (existing != null) {
                    return JSON.createObjectNode().put("salesId", existing).put("id", existing).put("existing", true);
                }
                Document reply = aif.call("create", createRequest(o, po));
                String id = "";
                for (Element kf : Soap.all(reply, "KeyField")) {
                    if (Soap.textOf(kf, "Field").equals("SalesId")) {
                        id = Soap.textOf(kf, "Value");
                    }
                }
                if (id.isEmpty()) {
                    throw new ConnectorException.Rejected("AX created no sales order and gave no SalesId");
                }
                return JSON.createObjectNode().put("salesId", id).put("id", id);
            }
            case "delete-sales-order" -> {
                String id = payload.path("salesId").asText("");
                if (id.isEmpty()) {
                    throw new ConnectorException.Invalid("delete-sales-order takes a create's result ({salesId})");
                }
                Document d = Soap.builder().newDocument();
                Element body = Soap.envelope(d, cfg.company());
                Element req = Soap.child(body, Soap.SERVICES, "SalesOrderServiceDeleteRequest");
                Element list = Soap.child(req, Soap.ENTITY, "EntityKeyList");
                Element key = Soap.child(list, Soap.KEY, "EntityKey");
                Element data = Soap.child(key, Soap.KEY, "KeyData");
                Element field = Soap.child(data, Soap.KEY, "KeyField");
                Soap.text(field, Soap.KEY, "Field", "SalesId");
                Soap.text(field, Soap.KEY, "Value", id);
                try {
                    aif.call("delete", d);
                } catch (ConnectorException.Rejected | IOException e) {
                    // A retried undo whose first try went through: the order is gone.
                    if (findBy("SalesId", id) != null) {
                        throw e;
                    }
                }
                return JSON.createObjectNode().put("salesId", id).put("deleted", true);
            }
            default -> throw new ConnectorException.Unsupported("operation " + operation);
        }
    }

    @Override
    public void confirm(String operation, JsonNode result) throws Exception {
        if (!operation.equals("create-sales-order")) {
            return;
        }
        // The order is read back by the SalesId AX answered.
        String id = result.path("salesId").asText("");
        if (id.isEmpty() || !id.equals(findBy("SalesId", id))) {
            throw new ConnectorException.NotFound("AX has no sales order " + id);
        }
    }

    @Override
    public List<CheckResult> check() {
        try {
            find("TURGON-CHECK");
            return List.of(CheckResult.pass("AIF SalesOrderService", "find answered for company " + cfg.company() + " at " + cfg.url()));
        } catch (ConnectorException.Unauthenticated e) {
            return List.of(CheckResult.fail("AIF SalesOrderService", e.getMessage(),
                    "check the user and password, and that the user may call the port's operations"));
        } catch (Exception e) {
            return List.of(CheckResult.fail("AIF SalesOrderService", String.valueOf(e.getMessage()),
                    "activate the HTTP inbound port with SalesOrderService's create, find and delete, and check the URL"));
        }
    }
}
