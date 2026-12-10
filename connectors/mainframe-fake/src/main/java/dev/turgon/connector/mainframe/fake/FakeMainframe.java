package dev.turgon.connector.mainframe.fake;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.node.ObjectNode;
import java.math.BigDecimal;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * The programs of a fake mainframe, run on records decoded with their
 * copybooks (examples/connections/zos-cics.yaml and ibmi-erp.yaml):
 *
 * <ul>
 *   <li>ORDCRT creates an order from ORD-REF, CUST-NO, ORD-DATE and
 *       LINE-COUNT lines of ITEM-NO, QTY and PRICE (zero: the item's
 *       price), answering ORDER-NO and ORD-TOTAL; an ORD-REF it already
 *       has answers that order again. RETURN-CODE 00, or 12 with
 *       RETURN-MSG for an unknown customer or item.
 *   <li>ORDCAN cancels ORDER-NO: 00, or 04 when there is no such order.
 *   <li>CUSTINQ answers CUST-NAME, CREDIT-LIMIT and BLOCKED for CUST-NO: 00,
 *       or 04 when there is none.
 * </ul>
 * Customers 1000 (Lovelace GmbH) and 2000 (Hopper Industries); items A100
 * (100.00) and A200 (235.00).
 */
public final class FakeMainframe {
    public static final FakeMainframe SHARED = new FakeMainframe();

    static final Map<String, String> CUSTOMERS = Map.of("1000", "LOVELACE GMBH", "2000", "HOPPER INDUSTRIES");
    static final Map<String, BigDecimal> ITEMS = Map.of("A100", new BigDecimal("100.00"), "A200", new BigDecimal("235.00"));

    /** An order the fake holds. */
    public record Order(String number, String reference, String customer, BigDecimal total, List<String> lines) {}

    private final Map<String, Order> orders = new LinkedHashMap<>();
    private int next = 1;
    /** Programs called, in order, for tests. */
    public final List<String> calls = java.util.Collections.synchronizedList(new ArrayList<>());

    public synchronized Map<String, Order> orders() {
        return new LinkedHashMap<>(orders);
    }

    public synchronized void reset() {
        orders.clear();
        next = 1;
        calls.clear();
    }

    /** Runs a program on its decoded record, which it changes into the reply. */
    public synchronized void run(String program, ObjectNode rec) {
        calls.add(program);
        switch (program) {
            case "ORDCRT" -> create(rec);
            case "ORDCAN" -> {
                Order o = orders.remove(rec.path("ORDER-NO").asText());
                status(rec, o == null ? "04" : "00", o == null ? "ORDER NOT FOUND" : "ORDER CANCELLED");
            }
            case "CUSTINQ" -> {
                String no = String.valueOf(rec.path("CUST-NO").asLong());
                String name = CUSTOMERS.get(no);
                if (name == null) {
                    status(rec, "04", "CUSTOMER NOT FOUND");
                    return;
                }
                rec.put("CUST-NAME", name).put("CREDIT-LIMIT", new BigDecimal("50000.00")).put("BLOCKED", "N");
                status(rec, "00", "");
            }
            default -> status(rec, "99", "PROGRAM " + program + " NOT FOUND");
        }
    }

    private void create(ObjectNode rec) {
        String ref = rec.path("ORD-REF").asText();
        for (Order o : orders.values()) {
            if (o.reference().equals(ref)) {
                rec.put("ORDER-NO", o.number()).put("ORD-TOTAL", o.total());
                status(rec, "00", "ORDER ALREADY ON FILE");
                return;
            }
        }
        String cust = String.valueOf(rec.path("CUST-NO").asLong());
        if (!CUSTOMERS.containsKey(cust)) {
            status(rec, "12", "CUSTOMER " + cust + " NOT FOUND");
            return;
        }
        int n = rec.path("LINE-COUNT").asInt();
        JsonNode ls = rec.path("ORD-LINE");
        if (n < 1 || n > ls.size()) {
            status(rec, "12", "LINE-COUNT " + n + " IS NOT VALID");
            return;
        }
        BigDecimal total = BigDecimal.ZERO;
        List<String> lines = new ArrayList<>();
        for (int i = 0; i < n; i++) {
            ObjectNode l = (ObjectNode) ls.get(i);
            String item = l.path("ITEM-NO").asText();
            BigDecimal price = l.path("PRICE").decimalValue();
            if (!ITEMS.containsKey(item)) {
                status(rec, "12", "ITEM " + item + " NOT FOUND");
                return;
            }
            if (price.signum() == 0) {
                price = ITEMS.get(item);
                l.put("PRICE", price);
            }
            total = total.add(price.multiply(l.path("QTY").decimalValue()));
            lines.add(item + " x " + l.path("QTY").decimalValue().stripTrailingZeros().toPlainString() + " @ " + price.toPlainString());
        }
        String no = String.format("ORD%07d", next++);
        total = total.setScale(2, java.math.RoundingMode.HALF_UP);
        orders.put(no, new Order(no, ref, cust, total, lines));
        rec.put("ORDER-NO", no).put("ORD-TOTAL", total);
        status(rec, "00", "ORDER CREATED");
    }

    private static void status(ObjectNode rec, String code, String msg) {
        rec.put("RETURN-CODE", code).put("RETURN-MSG", msg);
    }
}
