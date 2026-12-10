package dev.turgon.connector.legacy.pricecalc;

import com.fasterxml.jackson.databind.node.ObjectNode;
import java.math.BigDecimal;
import java.math.RoundingMode;

/**
 * PRICECALC (cobol/PRICECALC.cbl) translated by the advisor: every line needs a person's review against the original below.
 *
 * <p>rec holds the program's record: fields by their COBOL names, text as
 * strings, numbers as decimals with their pictures' scales, groups as
 * objects and OCCURS as arrays. run changes it as the program changes its
 * record.
 */
final class PricecalcProgram {
    private PricecalcProgram() {}

    @SuppressWarnings("unused")
    static void run(ObjectNode rec) {
        BigDecimal qty = rec.get("QTY").decimalValue();
        if (qty.signum() <= 0) {
            rec.put("RC", "08");
            return;
        }
        BigDecimal total = qty.multiply(rec.get("UNIT-PRICE").decimalValue());
        if (qty.compareTo(BigDecimal.valueOf(100)) >= 0) {
            total = total.multiply(new BigDecimal("0.95"));
        }
        rec.put("LINE-TOTAL", total.setScale(2, RoundingMode.HALF_UP));
        rec.put("RC", "00");
    }

    /** Keeps the compiler quiet about imports the translation may not use. */
    @SuppressWarnings("unused")
    private static final Class<?>[] USED = {BigDecimal.class, RoundingMode.class};
}

/*
 * The program's logic, as written (cobol/PRICECALC.cbl):
 *
 *     IF QTY NOT > 0
 *        MOVE '08' TO RC
 *        GOBACK
 *     END-IF.
 *     IF QTY >= 100
 *        COMPUTE LINE-TOTAL ROUNDED = QTY * UNIT-PRICE * 0.95
 *     ELSE
 *        COMPUTE LINE-TOTAL ROUNDED = QTY * UNIT-PRICE
 *     END-IF.
 *     MOVE '00' TO RC.
 *     GOBACK.
 */
