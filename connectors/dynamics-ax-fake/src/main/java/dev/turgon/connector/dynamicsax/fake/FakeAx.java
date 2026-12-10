package dev.turgon.connector.dynamicsax.fake;

import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;
import java.io.ByteArrayInputStream;
import java.io.IOException;
import java.math.BigDecimal;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import javax.xml.XMLConstants;
import javax.xml.parsers.DocumentBuilderFactory;
import org.w3c.dom.Document;
import org.w3c.dom.Element;
import org.w3c.dom.NodeList;

/**
 * A fake Dynamics AX 2012 AIF HTTP port for tests and demos: the standard
 * SalesOrderService's create, find (on one SalesTable field, Equal) and
 * delete, for one company, with Basic authentication. Like AIF it answers a
 * failed validation with a SOAP fault carrying the infolog's messages.
 * Customers US-001 and US-002; items D0001 (100.00) and D0002 (235.00).
 */
public final class FakeAx implements AutoCloseable {
    public static final String PATH = "/MicrosoftDynamicsAXAif60/TurgonSales/xppservice.svc";
    static final Map<String, String> CUSTOMERS = Map.of("US-001", "Contoso Retail San Diego", "US-002", "Contoso Retail Los Angeles");
    static final Map<String, BigDecimal> ITEMS = Map.of("D0001", new BigDecimal("100.00"), "D0002", new BigDecimal("235.00"));

    /** An order AX holds. */
    public record Order(String salesId, String customer, String purchaseOrder, List<Map<String, String>> lines) {}

    private final HttpServer server;
    private final String user, password, company;
    private final Map<String, Order> orders = new LinkedHashMap<>();
    private int next = 1;
    /** Actions called, in order, for tests. */
    public final List<String> calls = java.util.Collections.synchronizedList(new ArrayList<>());

    public FakeAx(int port, String user, String password, String company) throws IOException {
        this.user = user;
        this.password = password;
        this.company = company;
        server = HttpServer.create(new InetSocketAddress("127.0.0.1", port), 0);
        server.createContext(PATH, this::handle);
        server.start();
    }

    public String url() {
        return "http://127.0.0.1:" + server.getAddress().getPort() + PATH;
    }

    public synchronized Map<String, Order> orders() {
        return new LinkedHashMap<>(orders);
    }

    @Override
    public void close() {
        server.stop(0);
    }

    private void handle(HttpExchange ex) throws IOException {
        try (ex) {
            String want = "Basic " + Base64.getEncoder().encodeToString((user + ":" + password).getBytes(StandardCharsets.UTF_8));
            if (!want.equals(ex.getRequestHeaders().getFirst("Authorization"))) {
                ex.getResponseHeaders().add("WWW-Authenticate", "Basic realm=\"ax\"");
                ex.sendResponseHeaders(401, -1);
                return;
            }
            String action = String.valueOf(ex.getRequestHeaders().getFirst("SOAPAction")).replace("\"", "");
            action = action.substring(action.lastIndexOf('/') + 1);
            Document req;
            try {
                DocumentBuilderFactory f = DocumentBuilderFactory.newInstance();
                f.setNamespaceAware(true);
                f.setFeature("http://apache.org/xml/features/disallow-doctype-decl", true);
                f.setFeature(XMLConstants.FEATURE_SECURE_PROCESSING, true);
                req = f.newDocumentBuilder().parse(new ByteArrayInputStream(ex.getRequestBody().readAllBytes()));
            } catch (Exception e) {
                reply(ex, 400, fault("The message could not be read: " + e.getMessage()));
                return;
            }
            String co = text(req, "Company");
            if (!company.equalsIgnoreCase(co)) {
                reply(ex, 500, fault("Company '" + co + "' does not exist.", "The company does not exist: " + co));
                return;
            }
            calls.add(action);
            String body;
            synchronized (this) {
                body = switch (action) {
                    case "create" -> create(req);
                    case "find" -> find(req);
                    case "delete" -> delete(req);
                    default -> fault("The action " + action + " is not on this port.");
                };
            }
            reply(ex, body.contains("<s:Fault>") ? 500 : 200, body);
        }
    }

    private String create(Document req) {
        String cust = text(req, "CustAccount");
        if (!CUSTOMERS.containsKey(cust)) {
            return fault("Request Failed. See the Exception Log for details.", "Customer account " + cust + " does not exist.");
        }
        List<Map<String, String>> lines = new ArrayList<>();
        NodeList ls = req.getElementsByTagNameNS("*", "SalesLine");
        if (ls.getLength() == 0) {
            return fault("Request Failed. See the Exception Log for details.", "The order has no lines.");
        }
        for (int i = 0; i < ls.getLength(); i++) {
            Element l = (Element) ls.item(i);
            String item = text(l, "ItemId");
            if (!ITEMS.containsKey(item)) {
                return fault("Request Failed. See the Exception Log for details.", "Item number " + item + " does not exist.");
            }
            String price = text(l, "SalesPrice");
            lines.add(Map.of("ItemId", item, "SalesQty", text(l, "SalesQty"), "SalesPrice", price.isEmpty() ? ITEMS.get(item).toPlainString() : price));
        }
        String id = String.format("SO-%06d", next++);
        orders.put(id, new Order(id, cust, text(req, "PurchOrderFormNum"), lines));
        return envelope("<SalesOrderServiceCreateResponse xmlns=\"http://schemas.microsoft.com/dynamics/2008/01/services\">"
                + "<EntityKeyList xmlns=\"http://schemas.microsoft.com/dynamics/2006/02/documents/EntityKeyList\">"
                + "<EntityKey xmlns=\"http://schemas.microsoft.com/dynamics/2006/02/documents/EntityKey\"><KeyData><KeyField>"
                + "<Field>SalesId</Field><Value>" + id + "</Value></KeyField></KeyData></EntityKey></EntityKeyList>"
                + "</SalesOrderServiceCreateResponse>");
    }

    private String find(Document req) {
        String field = text(req, "FieldName"), value = text(req, "Value1");
        if (!text(req, "Operator").equals("Equal") || !(field.equals("PurchOrderFormNum") || field.equals("SalesId"))) {
            return fault("The fake finds by PurchOrderFormNum or SalesId, Equal.");
        }
        StringBuilder found = new StringBuilder();
        for (Order o : orders.values()) {
            if ((field.equals("SalesId") ? o.salesId() : o.purchaseOrder()).equals(value)) {
                found.append("<SalesTable class=\"entity\"><SalesId>").append(o.salesId()).append("</SalesId><CustAccount>")
                        .append(o.customer()).append("</CustAccount><PurchOrderFormNum>").append(escape(o.purchaseOrder()))
                        .append("</PurchOrderFormNum></SalesTable>");
            }
        }
        return envelope("<SalesOrderServiceFindResponse xmlns=\"http://schemas.microsoft.com/dynamics/2008/01/services\">"
                + "<SalesOrder xmlns=\"http://schemas.microsoft.com/dynamics/2008/01/documents/SalesOrder\">" + found + "</SalesOrder>"
                + "</SalesOrderServiceFindResponse>");
    }

    private String delete(Document req) {
        String id = text(req, "Value");
        if (orders.remove(id) == null) {
            return fault("Request Failed. See the Exception Log for details.", "Sales order " + id + " does not exist.");
        }
        return envelope("<SalesOrderServiceDeleteResponse xmlns=\"http://schemas.microsoft.com/dynamics/2008/01/services\"/>");
    }

    private static String text(org.w3c.dom.Node n, String local) {
        NodeList l = n instanceof Document d ? d.getElementsByTagNameNS("*", local) : ((Element) n).getElementsByTagNameNS("*", local);
        return l.getLength() == 0 ? "" : l.item(0).getTextContent().trim();
    }

    private static String escape(String s) {
        return s.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;");
    }

    private static String envelope(String body) {
        return "<s:Envelope xmlns:s=\"http://schemas.xmlsoap.org/soap/envelope/\"><s:Body>" + body + "</s:Body></s:Envelope>";
    }

    private static String fault(String msg, String... infolog) {
        StringBuilder log = new StringBuilder();
        for (String m : infolog) {
            log.append("<InfologMessage><InfologMessageType>Error</InfologMessageType><Message>").append(escape(m)).append("</Message></InfologMessage>");
        }
        return "<s:Envelope xmlns:s=\"http://schemas.xmlsoap.org/soap/envelope/\"><s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>"
                + escape(msg) + "</faultstring><detail><AifFault xmlns=\"http://schemas.microsoft.com/dynamics/2008/01/documents/Fault\">"
                + "<InfologMessageList>" + log + "</InfologMessageList></AifFault></detail></s:Fault></s:Body></s:Envelope>";
    }

    private static void reply(HttpExchange ex, int status, String body) throws IOException {
        byte[] b = body.getBytes(StandardCharsets.UTF_8);
        ex.getResponseHeaders().add("Content-Type", "text/xml; charset=utf-8");
        ex.sendResponseHeaders(status, b.length);
        ex.getResponseBody().write(b);
    }

    /** Runs a fake port: [port [user [password [company]]]]; prints each order made or deleted. */
    public static void main(String[] args) throws Exception {
        int port = args.length > 0 ? Integer.parseInt(args[0]) : 9480;
        FakeAx ax = new FakeAx(port, args.length > 1 ? args[1] : "ACME\\turgon", args.length > 2 ? args[2] : "ax-demo", args.length > 3 ? args[3] : "USMF");
        System.err.println("fake Dynamics AX AIF port at " + ax.url() + " (company USMF; customers US-001, US-002; items D0001, D0002)");
        Map<String, Order> seen = Map.of();
        while (true) {
            Thread.sleep(500);
            Map<String, Order> now = ax.orders();
            for (var e : now.entrySet()) {
                if (!seen.containsKey(e.getKey())) {
                    System.err.println("sales order " + e.getKey() + " created: customer " + e.getValue().customer() + ", PO " + e.getValue().purchaseOrder() + ", lines " + e.getValue().lines());
                }
            }
            for (String id : seen.keySet()) {
                if (!now.containsKey(id)) {
                    System.err.println("sales order " + id + " deleted");
                }
            }
            seen = now;
        }
    }
}
