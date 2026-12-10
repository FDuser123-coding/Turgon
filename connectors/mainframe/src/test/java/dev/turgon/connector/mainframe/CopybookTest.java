package dev.turgon.connector.mainframe;

import static org.junit.jupiter.api.Assertions.assertArrayEquals;
import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import dev.turgon.connector.sdk.ConnectorException;
import java.util.HexFormat;
import org.junit.jupiter.api.Test;

class CopybookTest {
    static final ObjectMapper JSON = new ObjectMapper();

    // Fixed format, as it sits in a PDS member: sequence numbers, comments.
    static final String ORDER = """
            000100* ORDCRT request: a sales order and its lines.
            000200 01  ORDER-REQUEST.
            000300     05  ORD-REF           PIC X(20).
            000400     05  CUST-NO           PIC 9(8).
            000500     05  ORD-DATE          PIC 9(8).
            000600     05  ORD-TOTAL         PIC S9(7)V99 COMP-3.
            000700     05  LINE-COUNT        PIC S9(4) COMP.
            000800     05  ORD-LINE OCCURS 3 TIMES.
            000900         10  ITEM-NO       PIC X(10).
            001000         10  QTY           PIC S9(5)V9(3).
            001100         10  PRICE         PIC S9(7)V99 COMP-3.
            001200     05  FILLER            PIC X(4).
            001300     05  STATUS-CODE       PIC XX.
            001400         88  OK            VALUE '00'.
            001500     05  ALT-STATUS REDEFINES STATUS-CODE PIC 99.
            """;

    @Test
    void layoutOfAFixedFormatCopybook() throws Exception {
        Copybook cb = Copybook.parse(ORDER, "IBM037");
        // 20 + 8 + 8 + 5 + 2 + 3 * (10 + 8 + 5) + 4 + 2
        assertEquals(118, cb.length());
        JsonNode d = cb.describe();
        assertEquals("ORD-TOTAL", d.get(3).path("name").asText());
        assertEquals(36, d.get(3).path("offset").asInt());
        assertEquals("packed", d.get(3).path("type").asText());
        assertEquals("ORD-LINE.QTY", d.get(6).path("name").asText());
    }

    @Test
    void ebcdicRoundTrip() throws Exception {
        Copybook cb = Copybook.parse(ORDER, "IBM037");
        JsonNode doc = JSON.readTree("""
                {"ORD-REF": "SHOPIFY-1001", "CUST-NO": 1000, "ORD-DATE": "20261210", "ORD-TOTAL": "-415.50", "LINE-COUNT": 2,
                 "ORD-LINE": [{"ITEM-NO": "M-1", "QTY": "2", "PRICE": "90.00"}, {"ITEM-NO": "M-2", "QTY": 1.5, "PRICE": 235}],
                 "STATUS-CODE": "00"}""");
        byte[] rec = cb.encode(doc);
        assertEquals(118, rec.length);
        // EBCDIC text: 'S' is E2, space 40.
        assertEquals((byte) 0xE2, rec[0]);
        assertEquals((byte) 0x40, rec[19]);
        // Packed -415.50 in 5 bytes: 00 00 41 55 0D.
        assertEquals("000041550d", HexFormat.of().formatHex(rec, 36, 41));
        // Binary 2 in 2 bytes.
        assertEquals("0002", HexFormat.of().formatHex(rec, 41, 43));
        JsonNode back = cb.decode(rec);
        assertEquals("SHOPIFY-1001", back.path("ORD-REF").asText());
        assertEquals(1000, back.path("CUST-NO").asInt());
        assertEquals("-415.50", back.path("ORD-TOTAL").decimalValue().toPlainString());
        assertEquals("1.500", back.path("ORD-LINE").get(1).path("QTY").decimalValue().toPlainString());
        assertEquals("0.00", back.path("ORD-LINE").get(2).path("PRICE").decimalValue().toPlainString(), "an occurrence not given is zero");
        assertEquals("", back.path("ORD-LINE").get(2).path("ITEM-NO").asText());
        assertEquals("00", back.path("STATUS-CODE").asText());
        assertTrue(back.path("ALT-STATUS").isMissingNode(), "a REDEFINES is not read");
        assertArrayEquals(rec, cb.encode(back));
    }

    @Test
    void zonedSignInTheLastZone() throws Exception {
        Copybook cb = Copybook.parse("01 R. 05 AMT PIC S9(3)V99. 05 N PIC 9(3).", "IBM037");
        byte[] rec = cb.encode(JSON.readTree("{\"AMT\": \"-12.34\", \"N\": 7}"));
        // F0 F1 F2 F3 D4: the last digit's zone D is the minus sign.
        assertEquals("f0f1f2f3d4f0f0f7", HexFormat.of().formatHex(rec));
        assertEquals("-12.34", cb.decode(rec).path("AMT").decimalValue().toPlainString());
        Copybook ascii = Copybook.parse("01 R. 05 AMT PIC S9(3)V99.", "US-ASCII");
        assertEquals("-12.34", ascii.decode(ascii.encode(JSON.readTree("{\"AMT\": -12.34}"))).path("AMT").decimalValue().toPlainString());
    }

    @Test
    void refusesWhatDoesNotFit() throws Exception {
        Copybook cb = Copybook.parse(ORDER, "IBM037");
        var e = assertThrows(ConnectorException.Invalid.class, () -> cb.encode(JSON.readTree("{\"ORD-REF\": \"" + "x".repeat(21) + "\"}")));
        assertTrue(e.getMessage().contains("ORD-REF holds 20"), e.getMessage());
        e = assertThrows(ConnectorException.Invalid.class, () -> cb.encode(JSON.readTree("{\"CUST-NO\": -5}")));
        assertTrue(e.getMessage().contains("unsigned"), e.getMessage());
        e = assertThrows(ConnectorException.Invalid.class, () -> cb.encode(JSON.readTree("{\"ORD-TOTAL\": 1.234}")));
        assertTrue(e.getMessage().contains("rounded"), e.getMessage());
        e = assertThrows(ConnectorException.Invalid.class, () -> cb.encode(JSON.readTree("{\"CUST-NO\": 123456789}")));
        assertTrue(e.getMessage().contains("8 digits"), e.getMessage());
        e = assertThrows(ConnectorException.Invalid.class, () -> cb.encode(JSON.readTree("{\"ORD-LINE\": [{}, {}, {}, {}]}")));
        assertTrue(e.getMessage().contains("occurs 3"), e.getMessage());
        assertThrows(ConnectorException.Invalid.class, () -> Copybook.parse("01 R. 05 A PIC ZZ9.99.", "IBM037"));
        assertThrows(ConnectorException.Invalid.class, () -> Copybook.parse("01 R. 05 A PIC X.", "NO-SUCH-CODEPAGE"));
        assertThrows(ConnectorException.Invalid.class, () -> cb.decode(new byte[10]));
    }

    // Free format, indented: the level numbers are not a sequence area.
    @Test
    void indentedFreeFormat() throws Exception {
        Copybook cb = Copybook.parse("01 REC.\n    05 CUST-NO PIC 9(6).\n    05 NAME PIC X(4).", "IBM037");
        assertEquals(10, cb.length());
    }

    @Test
    void refusesWhatItCannotLayOut() {
        for (String src : new String[] {
                "01 R.\n 05 N PIC 9.\n 05 A OCCURS 1 TO 10 TIMES DEPENDING ON N.\n  10 B PIC X.",
                "01 R.\n 05 A PIC S9(5) SIGN LEADING SEPARATE.",
                "01 R.\n 05 A PIC S9(9) COMP SYNC.",
                "01 R.\n 88 NOTHING VALUE 'X'."}) {
            assertThrows(ConnectorException.Invalid.class, () -> Copybook.parse(src, "IBM037"), src);
        }
    }

    @Test
    void refusesWhatWouldBeLost() throws Exception {
        Copybook cb = Copybook.parse("01 R.\n 05 A PIC X(3).\n 05 B PIC 9(3).", "IBM037");
        assertThrows(ConnectorException.Invalid.class, () -> cb.encode(JSON.readTree("{\"A\": {\"x\": 1}}")));
        assertThrows(ConnectorException.Invalid.class, () -> cb.encode(JSON.readTree("{\"B\": [5]}")));
        // The euro sign is not in code page 037.
        assertThrows(ConnectorException.Invalid.class, () -> cb.encode(JSON.readTree("{\"A\": \"5\u20ac\"}")));
    }

    @Test
    void blankSignedZonedIsZero() throws Exception {
        Copybook cb = Copybook.parse("01 R.\n 05 A PIC S9(3).", "IBM037");
        byte[] rec = {0x40, 0x40, 0x40};
        assertEquals(0, cb.decode(rec).get("A").decimalValue().signum());
    }

    @Test
    void numericFillerIsZeroedEveryTime() throws Exception {
        Copybook cb = Copybook.parse("01 R.\n 05 FILLER PIC S9(3) COMP-3 OCCURS 2.", "IBM037");
        assertEquals("000c000c", HexFormat.of().formatHex(cb.encode(JSON.readTree("{}"))));
    }

    @Test
    void occursOnceIsAList() throws Exception {
        Copybook cb = Copybook.parse("01 R.\n 05 A PIC X(2) OCCURS 1.", "IBM037");
        JsonNode back = cb.decode(cb.encode(JSON.readTree("{\"A\": [\"ab\"]}")));
        assertEquals("ab", back.get("A").get(0).asText());
    }
}
