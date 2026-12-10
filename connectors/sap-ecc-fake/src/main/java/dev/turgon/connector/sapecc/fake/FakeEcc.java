package dev.turgon.connector.sapecc.fake;

import dev.turgon.connector.sapecc.Rfc;
import java.math.BigDecimal;
import java.time.LocalDate;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.atomic.AtomicInteger;

/**
 * An in-memory SAP ECC answering the BAPIs the sap-ecc connector calls,
 * with SAP's rules where they matter: an order is kept only if
 * BAPI_TRANSACTION_COMMIT runs in the same session, a test run saves
 * nothing, customers can be blocked for sales, orders with a delivery
 * cannot be deleted, and unknown parameters fail as in JCo. Saving an order
 * sends an order confirmation (ORDRSP, basic type ORDERS05) to the
 * registered server programs over "tRFC": a transaction they fail is sent
 * again every half second, as SAP's SM58 does. Changing a customer, and
 * saving or deleting an order, writes change pointers (BDCP2) for the
 * message types active for their object class, read with RFC_READ_TABLE,
 * which returns rows in no particular order, as SAP's database may.
 *
 * <p>Customers 1000 (Ada Lovelace GmbH), 1001 (Hopper Labs) and 1002
 * (blocked); materials M-1, M-7, M-8 and M-9; sales area 1000/10/00.
 */
public final class FakeEcc {
    private static final Map<String, FakeEcc> SYSTEMS = new ConcurrentHashMap<>();
    static final Set<String> FUNCTIONS = Set.of("RFC_PING", "BAPI_SALESORDER_CREATEFROMDAT2", "BAPI_SALESORDER_GETLIST",
            "BAPI_SALESORDER_GETSTATUS", "BAPI_SALESORDER_CHANGE", "BAPI_TRANSACTION_COMMIT", "BAPI_TRANSACTION_ROLLBACK",
            "BAPI_CUSTOMER_GETDETAIL2", "IDOCTYPE_READ_COMPLETE", "RFC_GET_FUNCTION_INTERFACE", "DDIF_FIELDINFO_GET", "RFC_READ_TABLE",
            "BAPISDORDER_GETDETAILEDLIST", "BAPI_SALESORDER_SIMULATE");

    /** BDCP2's fields and their lengths as RFC_READ_TABLE gives them. */
    static final Map<String, Integer> BDCP2 = new LinkedHashMap<>();

    static {
        for (Object[] f : new Object[][] {{"MESTYPE", 30}, {"CPIDENT", 20}, {"PROCESS", 1}, {"TABNAME", 30}, {"TABKEY", 70},
                {"FLDNAME", 30}, {"CRETIME", 15}, {"ACTTIME", 15}, {"USRNAME", 12}, {"CDOBJCL", 15}, {"CDOBJID", 90},
                {"CDCHGNO", 10}, {"CDCHGID", 1}}) {
            BDCP2.put((String) f[0], (Integer) f[1]);
        }
    }

    /** Message types with change pointers active (BD50), by object class (BD52). Tests change them. */
    public final Map<String, String> activeMessageTypes = new ConcurrentHashMap<>(Map.of(
            "ZTURGON_DEBMAS", "DEBI", "ZTURGON_ORDERS", "VERKBELEG"));
    /** The change pointers, as rows of BDCP2. */
    public final List<Map<String, String>> changePointers = java.util.Collections.synchronizedList(new ArrayList<>());
    private final java.util.concurrent.atomic.AtomicLong cpidents = new java.util.concurrent.atomic.AtomicLong(100);
    private final AtomicInteger changeNumbers = new AtomicInteger(1);

    /** Dictionary structures: field -> {type, length, text}. Tests change them to see drift. */
    public final Map<String, Map<String, Object[]>> structures = new ConcurrentHashMap<>();

    /** The BAPIs' parameters: {class, name, structure or type, optional}. */
    static final Map<String, List<String[]>> INTERFACES = Map.of(
            "BAPI_SALESORDER_CREATEFROMDAT2", List.<String[]>of(new String[] {"I", "ORDER_HEADER_IN", "BAPISDHD1", ""},
                    new String[] {"I", "TESTRUN", "BAPIFLAG-BAPIFLAG", "X"}, new String[] {"E", "SALESDOCUMENT", "BAPIVBELN-VBELN", ""},
                    new String[] {"T", "RETURN", "BAPIRET2", "X"}, new String[] {"T", "ORDER_ITEMS_IN", "BAPISDITM", "X"},
                    new String[] {"T", "ORDER_PARTNERS", "BAPIPARNR", ""}, new String[] {"T", "ORDER_SCHEDULES_IN", "BAPISCHDL", "X"},
                    new String[] {"T", "ORDER_CONDITIONS_IN", "BAPICOND", "X"}),
            "BAPI_SALESORDER_SIMULATE", List.<String[]>of(new String[] {"I", "ORDER_HEADER_IN", "BAPISDHEAD", ""},
                    new String[] {"E", "RETURN", "BAPIRETURN", ""}, new String[] {"T", "ORDER_ITEMS_IN", "BAPIITEMIN", ""},
                    new String[] {"T", "ORDER_PARTNERS", "BAPIPARTNR", ""}, new String[] {"T", "ORDER_SCHEDULE_IN", "BAPISCHDL", "X"},
                    new String[] {"T", "ORDER_ITEMS_OUT", "BAPIITEMEX", "X"}),
            "BAPI_SALESORDER_GETLIST", List.<String[]>of(new String[] {"I", "CUSTOMER_NUMBER", "BAPI1007-CUSTOMER", ""},
                    new String[] {"I", "SALES_ORGANIZATION", "VBAK-VKORG", ""}, new String[] {"I", "PURCHASE_ORDER_NUMBER", "VBKD-BSTKD", "X"},
                    new String[] {"E", "RETURN", "BAPIRETURN", ""}, new String[] {"T", "SALES_ORDERS", "BAPIORDERS", ""}),
            "BAPI_SALESORDER_GETSTATUS", List.<String[]>of(new String[] {"I", "SALESDOCUMENT", "BAPIVBELN-VBELN", ""},
                    new String[] {"E", "RETURN", "BAPIRETURN", ""}, new String[] {"T", "STATUSINFO", "BAPISDSTAT", ""}),
            "BAPI_SALESORDER_CHANGE", List.<String[]>of(new String[] {"I", "SALESDOCUMENT", "BAPIVBELN-VBELN", ""},
                    new String[] {"I", "ORDER_HEADER_IN", "BAPISDH1", "X"}, new String[] {"I", "ORDER_HEADER_INX", "BAPISDH1X", ""},
                    new String[] {"I", "SIMULATION", "BAPIFLAG-BAPIFLAG", "X"}, new String[] {"T", "RETURN", "BAPIRET2", ""}),
            "BAPISDORDER_GETDETAILEDLIST", List.<String[]>of(new String[] {"I", "I_BAPI_VIEW", "ORDER_VIEW", ""},
                    new String[] {"T", "SALES_DOCUMENTS", "SALES_KEY", ""}, new String[] {"T", "ORDER_HEADERS_OUT", "BAPISDHD", "X"}),
            "BAPI_TRANSACTION_COMMIT", List.<String[]>of(new String[] {"I", "WAIT", "BAPITA-WAIT", "X"}, new String[] {"E", "RETURN", "BAPIRET2", ""}),
            "BAPI_TRANSACTION_ROLLBACK", List.<String[]>of(new String[] {"E", "RETURN", "BAPIRET2", ""}),
            "BAPI_CUSTOMER_GETDETAIL2", List.<String[]>of(new String[] {"I", "CUSTOMERNO", "BAPI1007-CUSTOMER", ""},
                    new String[] {"E", "CUSTOMERADDRESS", "BAPICUSTOMER_04", ""}, new String[] {"E", "RETURN", "BAPIRETURN1", ""}));

    private static Map<String, Object[]> structure(Object... f) {
        Map<String, Object[]> m = new LinkedHashMap<>();
        for (int i = 0; i < f.length; i += 4) {
            m.put((String) f[i], new Object[] {f[i + 1], f[i + 2], f[i + 3]});
        }
        return m;
    }

    public record Customer(String name, String street, String postalCode, String city, String country, boolean blocked) {}

    public record Order(String number, String customer, String salesOrg, String purchaseOrder, String date,
            List<Map<String, String>> items, boolean delivered, String deliveryBlock) {
        Order withBlock(String block) {
            return new Order(number, customer, salesOrg, purchaseOrder, date, items, delivered, block);
        }
    }

    /** Delivery blocks customized (TVLS): 01 credit limit, 02 missing documents, 03 manual check. */
    public static final Set<String> DELIVERY_BLOCKS = Set.of("01", "02", "03");

    private final Map<String, Customer> customers = new ConcurrentHashMap<>();
    private final Set<String> materials = ConcurrentHashMap.newKeySet();
    private final Map<String, Order> orders = new ConcurrentHashMap<>();
    /** Orders whose every item was rejected (VBUK-ABSTK C). */
    private final Set<String> rejected = ConcurrentHashMap.newKeySet();
    private final AtomicInteger next = new AtomicInteger(12000);
    private final Map<String, Integer> failures = new ConcurrentHashMap<>();
    private final Map<String, dev.turgon.connector.sapecc.IdocReceiver> programs = new ConcurrentHashMap<>();
    private final java.util.concurrent.LinkedBlockingDeque<Transaction> outbound = new java.util.concurrent.LinkedBlockingDeque<>();
    private final AtomicInteger docnums = new AtomicInteger(4711);
    /** Transactions SAP's partners accepted, in order, for tests. */
    public final List<Transaction> sent = java.util.Collections.synchronizedList(new ArrayList<>());
    private Thread sender;

    /** One tRFC transaction of IDocs, and how often it was tried. */
    public static final class Transaction {
        public final String tid;
        public final List<Map<String, String>> control;
        public final List<Map<String, String>> data;
        public volatile int attempts;
        public volatile String lastError = "";

        Transaction(String tid, List<Map<String, String>> control, List<Map<String, String>> data) {
            this.tid = tid;
            this.control = control;
            this.data = data;
        }
    }

    /** Registers a server program; IDocs go to every registered one. */
    public synchronized AutoCloseable register(String progid, dev.turgon.connector.sapecc.IdocReceiver receiver) {
        programs.put(progid, receiver);
        if (sender == null) {
            sender = new Thread(this::send, "fake-ecc-trfc");
            sender.setDaemon(true);
            sender.start();
        }
        return () -> programs.remove(progid, receiver);
    }

    /** Queues IDocs for the registered programs (outbound processing). */
    public void send(List<Map<String, String>> control, List<Map<String, String>> data) {
        outbound.add(new Transaction(java.util.UUID.randomUUID().toString().replace("-", "").substring(0, 24).toUpperCase(), control, data));
    }

    /** The transactions not yet accepted (SM58). */
    public List<Transaction> pending() {
        return List.copyOf(outbound);
    }

    private void send() {
        while (true) {
            Transaction t;
            try {
                t = outbound.takeFirst();
            } catch (InterruptedException e) {
                return;
            }
            var receivers = List.copyOf(programs.values());
            t.attempts++;
            try {
                if (receivers.isEmpty()) {
                    throw new IllegalStateException("no server program is registered");
                }
                receivers.getFirst().receive(t.tid, t.control, t.data);
                sent.add(t);
            } catch (Exception e) {
                t.lastError = e.getMessage();
                outbound.addFirst(t); // stays first: tRFC keeps the order
                try {
                    Thread.sleep(500);
                } catch (InterruptedException x) {
                    return;
                }
            }
        }
    }

    /** ORDERS05's segments, the fields the order confirmation fills (offsets as SAP gives them). */
    static final Map<String, List<Object[]>> ORDERS05 = new LinkedHashMap<>();

    static {
        ORDERS05.put("E1EDK01", List.of(new Object[] {"ACTION", 3}, new Object[] {"KZABS", 1}, new Object[] {"CURCY", 3},
                new Object[] {"HWAER", 3}, new Object[] {"WKURS", 12}, new Object[] {"ZTERM", 17}, new Object[] {"BSART", 4},
                new Object[] {"BELNR", 35}));
        ORDERS05.put("E1EDKA1", List.of(new Object[] {"PARVW", 3}, new Object[] {"PARTN", 17}, new Object[] {"LIFNR", 17},
                new Object[] {"NAME1", 35}));
        ORDERS05.put("E1EDK02", List.of(new Object[] {"QUALF", 3}, new Object[] {"BELNR", 35}, new Object[] {"POSNR", 6},
                new Object[] {"DATUM", 8}));
        ORDERS05.put("E1EDP01", List.of(new Object[] {"POSEX", 6}, new Object[] {"ACTION", 3}, new Object[] {"PSTYP", 1},
                new Object[] {"KZABS", 1}, new Object[] {"MENGE", 15}, new Object[] {"MENEE", 3}));
        ORDERS05.put("E1EDP19", List.of(new Object[] {"QUALF", 3}, new Object[] {"IDTNR", 35}, new Object[] {"KTEXT", 70}));
        ORDERS05.put("E1EDS01", List.of(new Object[] {"SUMID", 3}, new Object[] {"SUMME", 18}, new Object[] {"SUNIT", 3},
                new Object[] {"WAERQ", 3}));
    }

    /** A data record: the segment's fields laid out in SDATA. */
    static Map<String, String> record(String docnum, int segnum, int parent, int level, String segment, Map<String, String> values) {
        StringBuilder sdata = new StringBuilder();
        for (Object[] f : ORDERS05.get(segment)) {
            String v = values.getOrDefault((String) f[0], "");
            int len = (Integer) f[1];
            sdata.append(String.format("%-" + len + "s", v.length() > len ? v.substring(0, len) : v));
        }
        return Map.of("SEGNAM", segment, "DOCNUM", docnum, "SEGNUM", String.format("%06d", segnum),
                "PSGNUM", String.format("%06d", parent), "HLEVEL", String.format("%02d", level), "SDATA", sdata.toString());
    }

    /** The condition type a price may be entered with by hand. */
    public static final String MANUAL_PRICE = "PR00";

    /** Net prices per unit, in EUR. */
    static final Map<String, BigDecimal> PRICES = Map.of("M-1", new BigDecimal("100.00"), "M-7", new BigDecimal("49.90"),
            "M-8", new BigDecimal("12.50"), "M-9", new BigDecimal("7.00"));

    /** The order confirmation SAP's output determination (BA00) sends when an order is saved. */
    void confirmOrder(Order o) {
        String docnum = String.format("%016d", docnums.getAndIncrement());
        Map<String, String> control = Map.ofEntries(Map.entry("DOCNUM", docnum), Map.entry("IDOCTYP", "ORDERS05"),
                Map.entry("CIMTYP", ""), Map.entry("MESTYP", "ORDRSP"), Map.entry("SNDPRT", "LS"), Map.entry("SNDPRN", "ECCCLNT100"),
                Map.entry("RCVPRT", "LS"), Map.entry("RCVPRN", "TURGON"), Map.entry("CREDAT", o.date()), Map.entry("CRETIM", "120000"));
        List<Map<String, String>> data = new ArrayList<>();
        int seg = 0;
        Customer c = customers.get(o.customer());
        data.add(record(docnum, ++seg, 0, 1, "E1EDK01", Map.of("CURCY", "EUR", "BSART", "TA", "BELNR", o.number())));
        data.add(record(docnum, ++seg, 0, 2, "E1EDKA1", Map.of("PARVW", "AG", "PARTN", o.customer(), "NAME1", c == null ? "" : c.name())));
        data.add(record(docnum, ++seg, 0, 2, "E1EDK02", Map.of("QUALF", "001", "BELNR", o.purchaseOrder(), "DATUM", o.date())));
        for (Map<String, String> it : o.items()) {
            int item = ++seg;
            data.add(record(docnum, item, 0, 2, "E1EDP01", Map.of("POSEX", it.getOrDefault("ITM_NUMBER", ""),
                    "MENGE", it.getOrDefault("TARGET_QTY", ""), "MENEE", "ST")));
            data.add(record(docnum, ++seg, item, 3, "E1EDP19", Map.of("QUALF", "002", "IDTNR", it.getOrDefault("MATERIAL", ""))));
        }
        BigDecimal net = BigDecimal.ZERO;
        for (Map<String, String> it : o.items()) {
            BigDecimal price = it.containsKey("COND_VALUE") ? new BigDecimal(it.get("COND_VALUE")) : PRICES.getOrDefault(it.get("MATERIAL"), BigDecimal.ZERO);
            net = net.add(price.multiply(new BigDecimal(it.getOrDefault("TARGET_QTY", "0"))));
        }
        data.add(record(docnum, ++seg, 0, 1, "E1EDS01", Map.of("SUMID", "002", "SUMME", net.setScale(2, java.math.RoundingMode.HALF_UP).toPlainString(),
                "WAERQ", "EUR")));
        send(List.of(control), data);
    }
    /** RFC_READ_TABLE calls on VBUK, for tests. */
    public final AtomicInteger vbukReads = new AtomicInteger();
    /** Calls made, by function, for tests. */
    public final List<String> calls = java.util.Collections.synchronizedList(new ArrayList<>());

    public FakeEcc() {
        customers.put("0000001000", new Customer("Ada Lovelace GmbH", "Unter den Linden 1", "10117", "Berlin", "DE", false));
        customers.put("0000001001", new Customer("Hopper Labs", "1 Navy Way", "20301", "Arlington", "US", false));
        customers.put("0000001002", new Customer("Blocked Trading Ltd", "1 Main St", "EC1A", "London", "GB", true));
        materials.addAll(List.of("M-1", "M-7", "M-8", "M-9"));
        structures.put("BAPISDHD1", structure("DOC_TYPE", "CHAR", 4, "Sales Document Type", "SALES_ORG", "CHAR", 4, "Sales Organization",
                "DISTR_CHAN", "CHAR", 2, "Distribution Channel", "DIVISION", "CHAR", 2, "Division",
                "PURCH_NO_C", "CHAR", 35, "Customer purchase order number", "REQ_DATE_H", "DATS", 8, "Requested delivery date",
                "CURRENCY", "CUKY", 5, "Currency"));
        structures.put("BAPISDITM", structure("ITM_NUMBER", "NUMC", 6, "Item number", "MATERIAL", "CHAR", 18, "Material",
                "TARGET_QTY", "QUAN", 13, "Target quantity"));
        structures.put("BAPIPARNR", structure("PARTN_ROLE", "CHAR", 2, "Partner function", "PARTN_NUMB", "CHAR", 10, "Customer number"));
        structures.put("BAPISCHDL", structure("ITM_NUMBER", "NUMC", 6, "Item number", "REQ_QTY", "QUAN", 13, "Order quantity"));
        structures.put("BAPICOND", structure("ITM_NUMBER", "NUMC", 6, "Item number", "COND_TYPE", "CHAR", 4, "Condition type",
                "COND_VALUE", "DEC", 28, "Condition rate", "CURRENCY", "CUKY", 5, "Currency"));
        structures.put("BAPISDHEAD", structure("DOC_TYPE", "CHAR", 4, "Sales Document Type", "SALES_ORG", "CHAR", 4, "Sales Organization",
                "DISTR_CHAN", "CHAR", 2, "Distribution Channel", "DIVISION", "CHAR", 2, "Division",
                "REQ_DATE_H", "DATS", 8, "Requested delivery date", "CURRENCY", "CUKY", 5, "SD document currency"));
        structures.put("BAPIITEMIN", structure("ITM_NUMBER", "NUMC", 6, "Item number", "MATERIAL", "CHAR", 18, "Material",
                "REQ_QTY", "NUMC", 15, "Order quantity (three implied decimals)"));
        structures.put("BAPIPARTNR", structure("PARTN_ROLE", "CHAR", 2, "Partner function", "PARTN_NUMB", "CHAR", 10, "Customer number"));
        structures.put("BAPIITEMEX", structure("ITM_NUMBER", "NUMC", 6, "Item number", "NET_VALUE1", "CURR", 23, "Net value",
                "CURRENCY", "CUKY", 5, "Currency"));
        structures.put("BAPISDH1X", structure("UPDATEFLAG", "CHAR", 1, "Update indicator"));
        structures.put("BAPICUSTOMER_04", structure("NAME", "CHAR", 35, "Name", "STREET", "CHAR", 35, "Street",
                "POSTL_COD1", "CHAR", 10, "Postal code", "CITY", "CHAR", 35, "City", "COUNTRY", "CHAR", 3, "Country"));
        Map<String, Object[]> bdcp2 = new LinkedHashMap<>();
        BDCP2.forEach((f, len) -> bdcp2.put(f, new Object[] {"CHAR", len, f}));
        structures.put("BDCP2", bdcp2);
    }

    /** The system behind a destination host, shared by every connection to it. */
    public static FakeEcc system(String host) {
        return SYSTEMS.computeIfAbsent(host, h -> new FakeEcc());
    }

    public static void reset() {
        SYSTEMS.clear();
    }

    public Map<String, Order> orders() {
        return orders;
    }

    /** Makes the next {@code times} calls of function fail as a broken connection would. */
    public void fail(String function, int times) {
        failures.put(function, times);
    }

    /** Gives the order a delivery, after which SAP refuses to delete it. */
    public void deliver(String number) {
        orders.computeIfPresent(number, (k, o) -> new Order(o.number(), o.customer(), o.salesOrg(), o.purchaseOrder(),
                o.date(), o.items(), true, o.deliveryBlock()));
    }

    static Map<String, String> msg(String type, String id, String number, String text) {
        return Map.of("TYPE", type, "ID", id, "NUMBER", number, "MESSAGE", text);
    }

    /** Changes a customer's name, as XD02 does, with its change document and pointers. */
    public void changeCustomer(String number, String name, String user) {
        Customer c = customers.get(number);
        if (c == null) {
            throw new IllegalArgumentException("no customer " + number);
        }
        customers.put(number, new Customer(name, c.street(), c.postalCode(), c.city(), c.country(), c.blocked()));
        pointers("DEBI", number, "KNA1", "100" + number, user, "U", "NAME1");
    }

    /** Deletes a customer (archived, in a real system). */
    public void deleteCustomer(String number, String user) {
        customers.remove(number);
        pointers("DEBI", number, "KNA1", "100" + number, user, "D", "KEY");
    }

    /** One change document: a pointer per field, for each message type active for the object class. */
    void pointers(String objectClass, String objectId, String table, String key, String user, String kind, String... fields) {
        String changeNumber = String.format("%010d", changeNumbers.getAndIncrement());
        String now = java.time.format.DateTimeFormatter.ofPattern("yyyyMMddHHmmss").withZone(java.time.ZoneOffset.UTC)
                .format(java.time.Instant.now());
        for (var m : activeMessageTypes.entrySet()) {
            if (!m.getValue().equals(objectClass)) {
                continue;
            }
            for (String field : fields) {
                Map<String, String> row = new LinkedHashMap<>();
                row.put("MESTYPE", m.getKey());
                row.put("CPIDENT", String.format("%020d", cpidents.getAndIncrement()));
                row.put("PROCESS", "");
                row.put("TABNAME", table);
                row.put("TABKEY", key);
                row.put("FLDNAME", field);
                row.put("CRETIME", now);
                row.put("ACTTIME", now);
                row.put("USRNAME", user);
                row.put("CDOBJCL", objectClass);
                row.put("CDOBJID", objectId);
                row.put("CDCHGNO", changeNumber);
                row.put("CDCHGID", kind);
                changePointers.add(row);
            }
        }
    }

    /**
     * Rejects every item of an order with a reason for rejection, as a person would in VA02: its
     * overall rejection status becomes C, and change pointers are written (VBAP-ABGRU).
     */
    public boolean rejectOrder(String number, String user) {
        if (!orders.containsKey(number) || !rejected.add(number)) {
            return false;
        }
        pointers("VERKBELEG", number, "VBAP", "100" + number + "000010", user, "U", "ABGRU");
        return true;
    }

    /** Deletes an order, as a person would in VA02 (Sales document > Delete). */
    public boolean deleteOrder(String number, String user) {
        if (orders.remove(number) == null) {
            return false;
        }
        rejected.remove(number);
        pointers("VERKBELEG", number, "VBAK", "100" + number, user, "D", "KEY");
        return true;
    }

    /** RFC_READ_TABLE on VBUK (the orders' status): VBELN and ABSTK, by VBELN = '...' joined by OR. */
    private void readVbuk(Map<String, Object> p, Map<String, Object> out) {
        vbukReads.incrementAndGet();
        StringBuilder where = new StringBuilder();
        for (Map<String, String> o : FakeEcc.<List<Map<String, String>>>get(p, "OPTIONS", List.of())) {
            String line = o.get("TEXT");
            if (line.length() > 72) {
                throw new IllegalStateException("ABAP exception OPTION_NOT_VALID");
            }
            where.append(line).append(' ');
        }
        List<Map<String, String>> data = new ArrayList<>();
        for (String c : where.toString().trim().split("(?i)\\s+OR\\s+")) {
            var m = java.util.regex.Pattern.compile("\\s*VBELN\\s*=\\s*'([^']*)'\\s*").matcher(c);
            if (!m.matches()) {
                throw new IllegalStateException("ABAP exception OPTION_NOT_VALID");
            }
            String number = m.group(1);
            if (orders.containsKey(number)) {
                data.add(Map.of("WA", String.format("%-10s%s", number, rejected.contains(number) ? "C" : "A")));
            }
        }
        out.put("FIELDS", List.of(Map.of("FIELDNAME", "VBELN", "OFFSET", "000000", "LENGTH", "000010", "TYPE", "C"),
                Map.of("FIELDNAME", "ABSTK", "OFFSET", "000010", "LENGTH", "000001", "TYPE", "C")));
        out.put("DATA", data);
    }

    /** RFC_READ_TABLE on BDCP2: conditions joined by AND, in no particular order (newest first), cut at ROWCOUNT. */
    private void readTable(Map<String, Object> p, Map<String, Object> out) {
        allow("RFC_READ_TABLE", p, "QUERY_TABLE", "DELIMITER", "NO_DATA", "ROWSKIPS", "ROWCOUNT", "OPTIONS", "FIELDS");
        if ("VBUK".equals(get(p, "QUERY_TABLE", ""))) {
            readVbuk(p, out);
            return;
        }
        if (!"BDCP2".equals(get(p, "QUERY_TABLE", ""))) {
            throw new IllegalStateException("ABAP exception TABLE_NOT_AVAILABLE");
        }
        StringBuilder where = new StringBuilder();
        for (Map<String, String> o : FakeEcc.<List<Map<String, String>>>get(p, "OPTIONS", List.of())) {
            where.append(o.get("TEXT")).append(' ');
        }
        List<String[]> conds = new ArrayList<>();
        for (String c : where.toString().trim().split("(?i)\\s+AND\\s+")) {
            if (c.isBlank()) {
                continue;
            }
            var m = java.util.regex.Pattern.compile("(\\w+)\\s*(<=|>=|=|<|>)\\s*'([^']*)'").matcher(c.trim());
            if (!m.matches() || !BDCP2.containsKey(m.group(1))) {
                throw new IllegalStateException("ABAP exception OPTION_NOT_VALID");
            }
            conds.add(new String[] {m.group(1), m.group(2), m.group(3)});
        }
        List<String> names = new ArrayList<>();
        for (Map<String, String> f : FakeEcc.<List<Map<String, String>>>get(p, "FIELDS", List.of())) {
            names.add(f.get("FIELDNAME"));
        }
        if (names.isEmpty()) {
            names.addAll(BDCP2.keySet());
        }
        List<Map<String, String>> fields = new ArrayList<>();
        int offset = 0;
        for (String n : names) {
            Integer len = BDCP2.get(n);
            if (len == null) {
                throw new IllegalStateException("ABAP exception FIELD_NOT_VALID");
            }
            fields.add(Map.of("FIELDNAME", n, "OFFSET", String.format("%06d", offset), "LENGTH", String.format("%06d", len), "TYPE", "C"));
            offset += len;
        }
        if (offset > 512) {
            throw new IllegalStateException("ABAP exception DATA_BUFFER_EXCEEDED");
        }
        int max = Integer.parseInt(get(p, "ROWCOUNT", "0").trim());
        List<Map<String, String>> rows;
        synchronized (changePointers) {
            rows = new ArrayList<>(changePointers);
        }
        java.util.Collections.reverse(rows);
        List<Map<String, String>> data = new ArrayList<>();
        for (Map<String, String> row : rows) {
            if (!conds.stream().allMatch(c -> {
                int cmp = row.get(c[0]).compareTo(c[2]);
                return switch (c[1]) {
                    case "=" -> cmp == 0;
                    case ">" -> cmp > 0;
                    case ">=" -> cmp >= 0;
                    case "<" -> cmp < 0;
                    default -> cmp <= 0;
                };
            })) {
                continue;
            }
            if (max > 0 && data.size() == max) {
                break;
            }
            StringBuilder wa = new StringBuilder();
            for (String n : names) {
                wa.append(String.format("%-" + BDCP2.get(n) + "s", row.get(n)));
            }
            data.add(Map.of("WA", wa.toString().stripTrailing()));
        }
        out.put("FIELDS", fields);
        out.put("DATA", data);
    }

    /** A connection as the given user ("locked" fails to log on). */
    public Connection connect(String user) {
        return new Connection(this, user);
    }

    /** A connection: changes wait in the session's logical unit of work until committed. */
    public static final class Connection implements Rfc {
        private final FakeEcc ecc;
        private final String user;
        // Per thread, as JCoContext: set inside a session.
        private final ThreadLocal<List<Runnable>> luw = new ThreadLocal<>();

        Connection(FakeEcc ecc, String user) {
            this.ecc = ecc;
            this.user = user;
        }

        @Override
        public Map<String, Object> call(String function, Map<String, Object> params) throws Exception {
            ecc.calls.add(function);
            Integer left = ecc.failures.get(function);
            if (left != null && left > 0) {
                ecc.failures.put(function, left - 1);
                throw new java.io.IOException("connection reset by the SAP gateway");
            }
            if (user.equals("locked")) {
                throw new IllegalStateException("Name or password is incorrect (repeat logon)");
            }
            List<Runnable> work = luw.get();
            // Outside a session the context ends with the call: uncommitted work is lost, as in SAP.
            return ecc.handle(function, params, work == null ? new ArrayList<>() : work);
        }

        @Override
        public <T> T session(Work<T> work) throws Exception {
            begin();
            try {
                return work.run(this);
            } finally {
                end();
            }
        }

        /** Starts a session (JCoContext.begin). */
        public void begin() {
            luw.set(new ArrayList<>());
        }

        /** Ends it; uncommitted work is lost (JCoContext.end). */
        public void end() {
            luw.remove();
        }

        @Override
        public void ping() throws Exception {
            call("RFC_PING", Map.of());
        }

        @Override
        public boolean exists(String function) {
            return FUNCTIONS.contains(function);
        }

        @Override
        public String describe() {
            return "fake ECC (not a real SAP system)";
        }
    }

    private static void allow(String function, Map<String, Object> params, String... names) {
        Set<String> ok = Set.of(names);
        for (String p : params.keySet()) {
            if (!ok.contains(p)) {
                throw new IllegalArgumentException(function + " has no parameter " + p);
            }
        }
    }

    @SuppressWarnings("unchecked")
    private static <T> T get(Map<String, Object> params, String name, T empty) {
        Object v = params.get(name);
        return v == null ? empty : (T) v;
    }

    Map<String, Object> handle(String function, Map<String, Object> p, List<Runnable> luw) {
        Map<String, Object> out = new LinkedHashMap<>();
        switch (function) {
            case "RFC_PING" -> allow(function, p);
            case "BAPI_TRANSACTION_COMMIT" -> {
                allow(function, p, "WAIT");
                luw.forEach(Runnable::run);
                luw.clear();
                out.put("RETURN", Map.of());
            }
            case "BAPI_TRANSACTION_ROLLBACK" -> {
                allow(function, p);
                luw.clear();
                out.put("RETURN", Map.of());
            }
            case "BAPI_SALESORDER_CREATEFROMDAT2" -> create(p, luw, out);
            case "BAPI_SALESORDER_SIMULATE" -> simulate(p, out);
            case "BAPI_SALESORDER_GETLIST" -> {
                allow(function, p, "CUSTOMER_NUMBER", "SALES_ORGANIZATION", "PURCHASE_ORDER_NUMBER", "MATERIAL", "DOCUMENT_DATE");
                String po = get(p, "PURCHASE_ORDER_NUMBER", "");
                List<Map<String, String>> rows = new ArrayList<>();
                for (Order o : orders.values()) {
                    if (o.customer().equals(get(p, "CUSTOMER_NUMBER", "")) && o.salesOrg().equals(get(p, "SALES_ORGANIZATION", ""))
                            && (po.isEmpty() || o.purchaseOrder().equals(po))) {
                        rows.add(Map.of("SD_DOC", o.number(), "PURCH_NO_C", o.purchaseOrder(), "SOLD_TO", o.customer(), "DOC_DATE", o.date()));
                    }
                }
                out.put("RETURN", Map.of());
                out.put("SALES_ORDERS", rows);
            }
            case "BAPI_SALESORDER_GETSTATUS" -> {
                allow(function, p, "SALESDOCUMENT");
                Order o = orders.get(get(p, "SALESDOCUMENT", ""));
                if (o == null) {
                    out.put("RETURN", Map.of("TYPE", "E", "CODE", "V1302", "MESSAGE", "Sales document is not in the database"));
                    out.put("STATUSINFO", List.of());
                } else {
                    out.put("RETURN", Map.of());
                    out.put("STATUSINFO", List.of(Map.of("SD_DOC", o.number(), "PRC_STAT_H", o.delivered() ? "C" : "A",
                            "PURCH_NO", o.purchaseOrder())));
                }
            }
            case "BAPI_SALESORDER_CHANGE" -> {
                allow(function, p, "SALESDOCUMENT", "ORDER_HEADER_IN", "ORDER_HEADER_INX", "SIMULATION");
                String doc = get(p, "SALESDOCUMENT", "");
                Map<String, String> in = get(p, "ORDER_HEADER_IN", Map.of());
                Map<String, String> inx = get(p, "ORDER_HEADER_INX", Map.of());
                Order o = orders.get(doc);
                List<Map<String, String>> ret = new ArrayList<>();
                if (o == null) {
                    ret.add(msg("E", "V1", "302", "Sales document " + doc + " is not in the database"));
                } else if ("U".equals(inx.get("UPDATEFLAG")) && "X".equals(inx.get("DLV_BLOCK"))) {
                    String block = in.getOrDefault("DLV_BLOCK", "");
                    if (!block.isEmpty() && !DELIVERY_BLOCKS.contains(block)) {
                        ret.add(msg("E", "VL", "123", "Delivery block " + block + " is not defined"));
                    } else if (o.delivered()) {
                        ret.add(msg("E", "V1", "085", "Sales document " + doc + " is delivered: its delivery block cannot change"));
                    } else {
                        if (!"X".equals(p.get("SIMULATION"))) {
                            luw.add(() -> {
                                orders.computeIfPresent(doc, (k, cur) -> cur.withBlock(block));
                                pointers("VERKBELEG", doc, "VBAK", "100" + doc, "RFC_TURGON", "U", "LIFSK");
                            });
                        }
                        ret.add(msg("S", "V1", "042", "Standard Order " + doc + " has been saved"));
                    }
                } else if (!"D".equals(inx.get("UPDATEFLAG"))) {
                    ret.add(msg("E", "V4", "219", "Only deletion and the delivery block are supported by this fake"));
                } else if (o.delivered()) {
                    ret.add(msg("E", "V1", "084", "Sales document " + doc + " cannot be deleted: subsequent documents exist"));
                } else {
                    luw.add(() -> {
                        orders.remove(doc);
                        rejected.remove(doc);
                        pointers("VERKBELEG", doc, "VBAK", "100" + doc, "RFC_TURGON", "D", "KEY");
                    });
                    ret.add(msg("S", "V1", "041", "Standard Order " + doc + " has been deleted"));
                }
                out.put("RETURN", ret);
            }
            case "BAPISDORDER_GETDETAILEDLIST" -> {
                allow(function, p, "I_BAPI_VIEW", "SALES_DOCUMENTS");
                List<Map<String, String>> headers = new ArrayList<>();
                for (Map<String, String> k : FakeEcc.<List<Map<String, String>>>get(p, "SALES_DOCUMENTS", List.of())) {
                    Order o = orders.get(k.getOrDefault("VBELN", ""));
                    if (o != null) {
                        headers.add(Map.of("DOC_NUMBER", o.number(), "SOLD_TO", o.customer(), "PURCH_NO_C", o.purchaseOrder(),
                                "DLV_BLOCK", o.deliveryBlock(), "SALES_ORG", o.salesOrg()));
                    }
                }
                out.put("ORDER_HEADERS_OUT", headers);
            }
            case "BAPI_CUSTOMER_GETDETAIL2" -> {
                allow(function, p, "CUSTOMERNO", "COMPANYCODE");
                Customer c = customers.get(get(p, "CUSTOMERNO", ""));
                if (c == null) {
                    out.put("RETURN", Map.of("TYPE", "E", "ID", "F2", "NUMBER", "153", "MESSAGE", "The customer does not exist"));
                    out.put("CUSTOMERADDRESS", Map.of());
                } else {
                    out.put("RETURN", Map.of());
                    out.put("CUSTOMERADDRESS", Map.of("NAME", c.name(), "STREET", c.street(), "POSTL_COD1", c.postalCode(),
                            "CITY", c.city(), "COUNTRY", c.country()));
                }
            }
            case "RFC_READ_TABLE" -> readTable(p, out);
            case "RFC_GET_FUNCTION_INTERFACE" -> {
                allow(function, p, "FUNCNAME", "LANGUAGE", "NONE_UNICODE_LENGTH");
                List<String[]> params = INTERFACES.get(get(p, "FUNCNAME", ""));
                if (params == null) {
                    throw new IllegalStateException("ABAP exception FU_NOT_FOUND");
                }
                List<Map<String, String>> rows = new ArrayList<>();
                for (String[] q : params) {
                    rows.add(Map.of("PARAMCLASS", q[0], "PARAMETER", q[1], "TABNAME", q[2].contains("-") ? "" : q[2],
                            "EXID", q[2].contains("-") ? "C" : "u", "OPTIONAL", q[3], "FIELDNAME", "", "PARAMTEXT", q[1]));
                }
                out.put("PARAMS", rows);
            }
            case "DDIF_FIELDINFO_GET" -> {
                allow(function, p, "TABNAME", "LANGU", "ALL_TYPES");
                Map<String, Object[]> st = structures.get(get(p, "TABNAME", ""));
                List<Map<String, String>> rows = new ArrayList<>();
                if (st != null) {
                    st.forEach((f, d) -> rows.add(Map.of("FIELDNAME", f, "DATATYPE", (String) d[0], "LENG", String.format("%06d", (Integer) d[1]),
                            "FIELDTEXT", (String) d[2], "KEYFLAG", "")));
                }
                out.put("DFIES_TAB", rows);
            }
            case "IDOCTYPE_READ_COMPLETE" -> {
                allow(function, p, "PI_IDOCTYP", "PI_CIMTYP", "PI_RELEASE", "PI_APPLREL");
                List<Map<String, String>> segments = new ArrayList<>(), fields = new ArrayList<>();
                if ("ORDERS05".equals(get(p, "PI_IDOCTYP", ""))) {
                    int nr = 0;
                    for (var seg : ORDERS05.entrySet()) {
                        segments.add(Map.of("SEGMENTTYP", seg.getKey(), "NR", String.format("%04d", ++nr)));
                        int at = 64; // SDATA starts after the data record's 63-byte header
                        for (Object[] f : seg.getValue()) {
                            fields.add(Map.of("SEGMENTTYP", seg.getKey(), "FIELDNAME", (String) f[0], "DATATYPE", "CHAR",
                                    "BYTE_FIRST", String.format("%06d", at), "EXTLEN", String.format("%06d", (Integer) f[1])));
                            at += (Integer) f[1];
                        }
                    }
                }
                out.put("PT_SEGMENTS", segments);
                out.put("PT_FIELDS", fields);
            }
            default -> throw new IllegalStateException("function module " + function + " is not in the repository");
        }
        return out;
    }

    /** Prices an order without saving it: one row per item, with SAP's net value (NET_VALUE1). */
    private void simulate(Map<String, Object> p, Map<String, Object> out) {
        allow("BAPI_SALESORDER_SIMULATE", p, "ORDER_HEADER_IN", "ORDER_PARTNERS", "ORDER_ITEMS_IN", "ORDER_SCHEDULE_IN");
        Map<String, String> h = get(p, "ORDER_HEADER_IN", Map.of());
        List<Map<String, String>> partners = get(p, "ORDER_PARTNERS", List.of());
        List<Map<String, String>> items = get(p, "ORDER_ITEMS_IN", List.of());
        String soldTo = partners.stream().filter(x -> "AG".equals(x.get("PARTN_ROLE"))).map(x -> x.get("PARTN_NUMB")).findFirst().orElse("");
        List<Map<String, String>> rows = new ArrayList<>();
        out.put("ORDER_ITEMS_OUT", rows);
        if (!"1000".equals(h.get("SALES_ORG")) || !"10".equals(h.get("DISTR_CHAN")) || !"00".equals(h.get("DIVISION"))) {
            out.put("RETURN", Map.of("TYPE", "E", "CODE", "V1312", "MESSAGE", "Sales area is not defined"));
            return;
        }
        if (!customers.containsKey(soldTo)) {
            out.put("RETURN", Map.of("TYPE", "E", "CODE", "V1390", "MESSAGE", "Sold-to party " + soldTo + " not maintained for sales area"));
            return;
        }
        // The order's currency, if SAP prices in it (EUR and USD here, at the
        // same rates); otherwise the customer's, EUR.
        String currency = h.getOrDefault("CURRENCY", "");
        if (!currency.equals("EUR") && !currency.equals("USD")) {
            currency = "EUR";
        }
        for (Map<String, String> it : items) {
            BigDecimal price = PRICES.get(it.get("MATERIAL"));
            if (price == null) {
                out.put("RETURN", Map.of("TYPE", "E", "CODE", "V1392", "MESSAGE", "Material " + it.get("MATERIAL") + " does not exist"));
                rows.clear();
                return;
            }
            // REQ_QTY has three implied decimals: 2000 is two units.
            BigDecimal qty = new BigDecimal(it.getOrDefault("REQ_QTY", "0")).movePointLeft(3);
            rows.add(Map.of("ITM_NUMBER", it.get("ITM_NUMBER"), "MATERIAL", it.get("MATERIAL"),
                    "NET_VALUE1", price.multiply(qty).setScale(2, java.math.RoundingMode.HALF_UP).toPlainString(), "CURRENCY", currency));
        }
        out.put("RETURN", Map.of());
    }

    private void create(Map<String, Object> p, List<Runnable> luw, Map<String, Object> out) {
        allow("BAPI_SALESORDER_CREATEFROMDAT2", p, "ORDER_HEADER_IN", "ORDER_PARTNERS", "ORDER_ITEMS_IN",
                "ORDER_SCHEDULES_IN", "ORDER_CONDITIONS_IN", "TESTRUN");
        Map<String, String> h = get(p, "ORDER_HEADER_IN", Map.of());
        List<Map<String, String>> partners = get(p, "ORDER_PARTNERS", List.of());
        List<Map<String, String>> items = get(p, "ORDER_ITEMS_IN", List.of());
        List<Map<String, String>> ret = new ArrayList<>();
        String soldTo = partners.stream().filter(x -> "AG".equals(x.get("PARTN_ROLE"))).map(x -> x.get("PARTN_NUMB")).findFirst().orElse("");
        Customer c = customers.get(soldTo);
        if (!"1000".equals(h.get("SALES_ORG")) || !"10".equals(h.get("DISTR_CHAN")) || !"00".equals(h.get("DIVISION"))) {
            ret.add(msg("E", "V1", "312", "Sales area " + h.get("SALES_ORG") + "/" + h.get("DISTR_CHAN") + "/" + h.get("DIVISION") + " is not defined"));
        }
        if (c == null) {
            ret.add(msg("E", "V1", "390", "Sold-to party " + soldTo + " not maintained for sales area"));
        } else if (c.blocked()) {
            ret.add(msg("E", "V1", "462", "Sold-to party " + soldTo + " is blocked for sales"));
        }
        if (items.isEmpty()) {
            ret.add(msg("E", "V1", "261", "Enter at least one item"));
        }
        for (Map<String, String> it : items) {
            if (!materials.contains(it.get("MATERIAL"))) {
                ret.add(msg("E", "V1", "392", "Material " + it.get("MATERIAL") + " does not exist"));
            } else if (new BigDecimal(it.getOrDefault("TARGET_QTY", "0")).signum() <= 0) {
                ret.add(msg("E", "V1", "393", "Item " + it.get("ITM_NUMBER") + ": enter a quantity"));
            }
        }
        // Manual price conditions: PR00, the price, may be entered by hand;
        // the item keeps the rate in place of the material's price.
        Map<String, String> manual = new HashMap<>();
        List<Map<String, String>> conds = get(p, "ORDER_CONDITIONS_IN", List.of());
        for (Map<String, String> cond : conds) {
            if (!MANUAL_PRICE.equals(cond.get("COND_TYPE"))) {
                ret.add(msg("E", "V1", "502", "Condition " + cond.get("COND_TYPE") + " is not allowed to be entered manually"));
                continue;
            }
            try {
                new BigDecimal(cond.getOrDefault("COND_VALUE", ""));
            } catch (NumberFormatException e) {
                ret.add(msg("E", "V1", "503", "Item " + cond.get("ITM_NUMBER") + ": enter a condition value"));
                continue;
            }
            manual.put(cond.get("ITM_NUMBER"), cond.get("COND_VALUE"));
        }
        if (!manual.isEmpty()) {
            List<Map<String, String>> priced = new ArrayList<>();
            for (Map<String, String> it : items) {
                Map<String, String> m = new HashMap<>(it);
                if (manual.containsKey(it.get("ITM_NUMBER"))) {
                    m.put("COND_VALUE", manual.get(it.get("ITM_NUMBER")));
                }
                priced.add(m);
            }
            items = priced;
        }
        if (!ret.isEmpty()) {
            out.put("SALESDOCUMENT", "");
            out.put("RETURN", ret);
            return;
        }
        if ("X".equals(p.get("TESTRUN"))) {
            ret.add(msg("S", "V4", "233", "SALES_HEADER_IN has been processed successfully"));
            ret.add(msg("S", "V4", "233", "SALES_ITEM_IN has been processed successfully"));
            out.put("SALESDOCUMENT", "");
            out.put("RETURN", ret);
            return;
        }
        String number = String.format("%010d", next.getAndIncrement());
        String date = h.getOrDefault("REQ_DATE_H", LocalDate.now().toString().replace("-", ""));
        Order o = new Order(number, soldTo, h.get("SALES_ORG"), h.getOrDefault("PURCH_NO_C", ""), date, List.copyOf(items), false, "");
        luw.add(() -> {
            orders.put(number, o);
            pointers("VERKBELEG", number, "VBAK", "100" + number, "RFC_TURGON", "I", "KEY");
            confirmOrder(o);
        });
        ret.add(msg("S", "V1", "311", "Standard Order " + number + " has been saved"));
        out.put("SALESDOCUMENT", number);
        out.put("RETURN", ret);
    }
}
