package dev.turgon.connector.legacy.pricecalc;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import java.util.Map;
import org.junit.jupiter.api.Test;

/** Cases drawn from PRICECALC's logic by the advisor. Add cases from production records before relying on it. */
class PricecalcProgramTest {
    static final ObjectMapper JSON = new ObjectMapper();

    @Test
    void copybookParses() {
        assertTrue(PricecalcEndpoint.RECORD.length() > 0);
    }

    static void expect(String input, String expected) throws Exception {
        JsonNode out = PricecalcEndpoint.run(JSON.readTree(input));
        for (Map.Entry<String, JsonNode> e : JSON.readTree(expected).properties()) {
            JsonNode got = out.path(e.getKey());
            if (e.getValue().isNumber() && got.isNumber()) {
                assertEquals(0, e.getValue().decimalValue().compareTo(got.decimalValue()), e.getKey() + ": " + got);
            } else {
                assertEquals(e.getValue().asText().strip(), got.asText().strip(), e.getKey());
            }
        }
    }

    @Test
    void case1() throws Exception {
        // under 100 pieces
        expect("{\"QTY\":10,\"UNIT-PRICE\":2.5}", "{\"LINE-TOTAL\":25,\"RC\":\"00\"}");
    }

    @Test
    void case2() throws Exception {
        // 5% off from 100 "pieces"
        expect("{\"QTY\":100,\"UNIT-PRICE\":1.99}", "{\"LINE-TOTAL\":189.05,\"RC\":\"00\"}");
    }
}
