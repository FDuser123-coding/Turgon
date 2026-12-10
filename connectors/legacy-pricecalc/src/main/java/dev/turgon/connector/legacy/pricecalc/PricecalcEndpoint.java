package dev.turgon.connector.legacy.pricecalc;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.node.ObjectNode;
import dev.turgon.connector.mainframe.Copybook;
import dev.turgon.connector.sdk.CheckResult;
import dev.turgon.connector.sdk.ConnectorException;
import dev.turgon.connector.sdk.Endpoint;
import java.io.IOException;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.util.List;

/**
 * Runs PRICECALC's logic on a record: the payload's fields, by their COBOL
 * names, are checked against the program's copybook (sizes, pictures),
 * then run through the translated logic; the result is the record as the
 * program leaves it. The logic is a computation: a retried call computes
 * the same record again.
 */
final class PricecalcEndpoint implements Endpoint {
    static final Copybook RECORD = load();

    static Copybook load() {
        try (InputStream in = PricecalcEndpoint.class.getResourceAsStream("/pricecalc.cpy")) {
            return Copybook.parse(new String(in.readAllBytes(), StandardCharsets.UTF_8), "IBM037");
        } catch (IOException | ConnectorException.Invalid e) {
            throw new IllegalStateException("the copybook of PRICECALC: " + e.getMessage(), e);
        }
    }

    /** The payload as the program would see it: encoded and decoded with its copybook. */
    static ObjectNode record(JsonNode payload) throws ConnectorException.Invalid {
        if (payload == null || !payload.isObject()) {
            throw new ConnectorException.Invalid("the payload must be an object of PRICECALC's fields");
        }
        return RECORD.decode(RECORD.encode(payload));
    }

    static ObjectNode run(JsonNode payload) throws Exception {
        ObjectNode rec = record(payload);
        try {
            PricecalcProgram.run(rec);
        } catch (UnsupportedOperationException e) {
            throw new ConnectorException.Unsupported(e.getMessage());
        } catch (ArithmeticException | IllegalArgumentException e) {
            throw new ConnectorException.Rejected("PRICECALC: " + e.getMessage());
        }
        // The record as the program would leave it: a value its picture
        // cannot hold is refused, where COBOL would cut its high digits.
        try {
            return RECORD.decode(RECORD.encode(rec));
        } catch (ConnectorException.Invalid e) {
            throw new ConnectorException.Rejected("PRICECALC's result does not fit its record: " + e.getMessage());
        }
    }

    @Override
    public JsonNode simulate(String operation, JsonNode payload) throws Exception {
        return run(payload);
    }

    @Override
    public JsonNode commit(String operation, String idempotencyKey, JsonNode payload) throws Exception {
        return run(payload);
    }

    @Override
    public List<CheckResult> check() {
        return List.of(CheckResult.pass("copybook", "PRICECALC's record is " + RECORD.length() + " bytes"));
    }
}
