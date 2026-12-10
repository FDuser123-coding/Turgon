package dev.turgon.connector.dynamicsax;

import java.io.ByteArrayInputStream;
import java.io.StringWriter;
import java.util.ArrayList;
import java.util.List;
import javax.xml.XMLConstants;
import javax.xml.parsers.DocumentBuilder;
import javax.xml.parsers.DocumentBuilderFactory;
import javax.xml.transform.OutputKeys;
import javax.xml.transform.TransformerFactory;
import javax.xml.transform.dom.DOMSource;
import javax.xml.transform.stream.StreamResult;
import org.w3c.dom.Document;
import org.w3c.dom.Element;
import org.w3c.dom.Node;
import org.w3c.dom.NodeList;

/**
 * SOAP 1.1 envelopes for AIF services, built and read with the DOM, so a
 * value is always text and never markup.
 */
final class Soap {
    static final String ENV = "http://schemas.xmlsoap.org/soap/envelope/";
    static final String SERVICES = "http://schemas.microsoft.com/dynamics/2008/01/services";
    static final String CONTEXT = "http://schemas.microsoft.com/dynamics/2010/01/datacontracts";
    static final String ENTITY = "http://schemas.microsoft.com/dynamics/2006/02/documents/EntityKeyList";
    static final String KEY = "http://schemas.microsoft.com/dynamics/2006/02/documents/EntityKey";
    static final String CRITERIA = "http://schemas.microsoft.com/dynamics/2006/02/documents/QueryCriteria";
    static final String SALES_ORDER = "http://schemas.microsoft.com/dynamics/2008/01/documents/SalesOrder";

    private Soap() {}

    static DocumentBuilder builder() throws Exception {
        DocumentBuilderFactory f = DocumentBuilderFactory.newInstance();
        f.setNamespaceAware(true);
        // No DTDs or external entities: a reply is data, never a fetch.
        f.setFeature("http://apache.org/xml/features/disallow-doctype-decl", true);
        f.setFeature(XMLConstants.FEATURE_SECURE_PROCESSING, true);
        f.setXIncludeAware(false);
        f.setExpandEntityReferences(false);
        return f.newDocumentBuilder();
    }

    /** A new envelope whose header carries AX's CallContext for a company; returns its Body. */
    static Element envelope(Document d, String company) {
        Element env = d.createElementNS(ENV, "s:Envelope");
        d.appendChild(env);
        Element header = child(env, ENV, "s:Header");
        Element ctx = child(header, CONTEXT, "CallContext");
        text(ctx, CONTEXT, "Company", company);
        return child(env, ENV, "s:Body");
    }

    static Element child(Element parent, String ns, String name) {
        Element e = parent.getOwnerDocument().createElementNS(ns, name);
        parent.appendChild(e);
        return e;
    }

    static Element text(Element parent, String ns, String name, String value) {
        Element e = child(parent, ns, name);
        e.setTextContent(value);
        return e;
    }

    static String serialize(Document d) throws Exception {
        var t = TransformerFactory.newInstance().newTransformer();
        t.setOutputProperty(OutputKeys.OMIT_XML_DECLARATION, "no");
        StringWriter w = new StringWriter();
        t.transform(new DOMSource(d), new StreamResult(w));
        return w.toString();
    }

    static Document parse(byte[] body) throws Exception {
        return builder().parse(new ByteArrayInputStream(body));
    }

    /** The first element with this local name anywhere under node, or null. */
    static Element first(Node node, String local) {
        NodeList all = node instanceof Document doc ? doc.getElementsByTagNameNS("*", local) : ((Element) node).getElementsByTagNameNS("*", local);
        return all.getLength() == 0 ? null : (Element) all.item(0);
    }

    static List<Element> all(Node node, String local) {
        NodeList all = node instanceof Document doc ? doc.getElementsByTagNameNS("*", local) : ((Element) node).getElementsByTagNameNS("*", local);
        List<Element> out = new ArrayList<>();
        for (int i = 0; i < all.getLength(); i++) {
            out.add((Element) all.item(i));
        }
        return out;
    }

    static String textOf(Node node, String local) {
        Element e = first(node, local);
        return e == null ? "" : e.getTextContent().trim();
    }
}
