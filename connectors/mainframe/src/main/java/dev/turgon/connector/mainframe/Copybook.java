package dev.turgon.connector.mainframe;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ArrayNode;
import com.fasterxml.jackson.databind.node.ObjectNode;
import dev.turgon.connector.sdk.ConnectorException;
import java.math.BigDecimal;
import java.nio.ByteBuffer;
import java.nio.CharBuffer;
import java.nio.charset.CharacterCodingException;
import java.nio.charset.CodingErrorAction;
import java.math.BigInteger;
import java.math.RoundingMode;
import java.nio.charset.Charset;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import java.util.Locale;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * A COBOL copybook's record layout, and the records it describes as JSON.
 *
 * <p>It reads the data division entries programs share their records with:
 * level numbers 01-49, group items, {@code PIC X(n)} and {@code A(n)}
 * (text), {@code 9}, {@code S9}, implied decimals {@code V9} (zoned
 * decimal, the sign over the last digit), {@code COMP-3}/{@code PACKED-DECIMAL}
 * (packed), {@code COMP}/{@code COMP-4}/{@code BINARY}/{@code COMP-5}
 * (big-endian binary of 2, 4 or 8 bytes), {@code OCCURS n TIMES} (fixed),
 * {@code FILLER}, {@code REDEFINES} (skipped: the first layout wins), and
 * level 88 condition names (skipped). Text is in the record's encoding
 * (EBCDIC code page 037 by default; IBM i: 037 or 280 for Italy), padded
 * with spaces.
 *
 * <p>A field's JSON name is its COBOL name ({@code CUST-NO}); a group is an
 * object, an OCCURS an array. Numbers come out as JSON numbers with their
 * scale ({@code 12.50}); text trimmed of trailing spaces.
 */
public final class Copybook {
    private static final ObjectMapper JSON = new ObjectMapper();

    /** One item: a group (children) or an elementary field. */
    public record Item(int level, String name, int offset, int length, Kind kind, int digits, int scale, boolean signed,
            int occurs, List<Item> children, boolean array) {
        public boolean group() {
            return kind == Kind.GROUP;
        }
    }

    public enum Kind { GROUP, TEXT, ZONED, PACKED, BINARY }

    private final List<Item> items;
    private final int length;
    private final Charset charset;

    private Copybook(List<Item> items, int length, Charset charset) {
        this.items = items;
        this.length = length;
        this.charset = charset;
    }

    /** The record's length in bytes. */
    public int length() {
        return length;
    }

    /** The top-level elementary field of that name (not in a group, not repeated), or null. */
    public Item field(String name) {
        for (Item it : items) {
            if (it.name().equals(name) && !it.group() && !it.array() && it.occurs() > 0) {
                return it;
            }
        }
        return null;
    }

    /** The top-level items (the 01 level's children, or the 01 items themselves). */
    public List<Item> items() {
        return items;
    }

    private static final Pattern PIC = Pattern.compile("(?i)\\bPIC(?:TURE)?\\s+(?:IS\\s+)?(\\S+)");
    private static final Pattern OCCURS = Pattern.compile("(?i)\\bOCCURS\\s+(\\d+)(?:\\s+TIMES)?");
    private static final Pattern USAGE = Pattern.compile("(?i)\\b(COMP-3|PACKED-DECIMAL|COMP-5|COMP-4|COMPUTATIONAL-3|COMPUTATIONAL|COMP|BINARY|DISPLAY)\\b");

    private record Entry(int level, String name, String rest) {}

    /** Parses a copybook's text; charset names the record's encoding (IBM037, IBM280, US-ASCII...). */
    public static Copybook parse(String source, String charset) throws ConnectorException.Invalid {
        Charset cs;
        try {
            cs = Charset.forName(charset);
        } catch (Exception e) {
            throw new ConnectorException.Invalid("encoding " + charset + " is not known (IBM037, IBM280, IBM1047, US-ASCII...)");
        }
        List<Entry> entries = entries(source);
        if (entries.isEmpty()) {
            throw new ConnectorException.Invalid("the copybook has no data entries");
        }
        int[] pos = {0};
        int i0 = 0;
        // A single 01 record: its children are the layout.
        List<Item> top;
        if (entries.getFirst().level() == 1 && entries.stream().filter(e -> e.level() == 1).count() == 1) {
            top = children(entries, 1, 1, pos, entries.getFirst().level());
        } else {
            top = children(entries, i0, 0, pos, 0);
        }
        if (pos[0] == 0) {
            throw new ConnectorException.Invalid("the copybook describes no fields");
        }
        return new Copybook(top, pos[0], cs);
    }

    /** The entries, each ending with a period, without comments, sequence numbers or 88 levels. */
    private static List<Entry> entries(String source) {
        StringBuilder text = new StringBuilder();
        String[] lines = source.split("\\R");
        boolean fixed = fixedFormat(lines);
        for (String raw : lines) {
            String line = raw;
            // Fixed format: columns 1-6 are a sequence number, 7 the indicator.
            if (fixed && line.length() >= 7) {
                if (line.charAt(6) == '*' || line.charAt(6) == '/') {
                    continue;
                }
                line = line.length() > 72 ? line.substring(7, 72) : line.substring(7);
            }
            String t = line.strip();
            if (t.startsWith("*") || t.startsWith("*>") || t.isEmpty()) {
                continue;
            }
            int c = t.indexOf("*>");
            if (c >= 0) {
                t = t.substring(0, c);
            }
            text.append(t).append(' ');
        }
        List<Entry> out = new ArrayList<>();
        for (String stmt : text.toString().split("\\.(\\s|$)")) {
            String s = stmt.strip();
            if (s.isEmpty()) {
                continue;
            }
            String[] f = s.split("\\s+", 3);
            if (!f[0].matches("\\d{1,2}")) {
                continue; // not a data entry (COPY, a stray word)
            }
            int level = Integer.parseInt(f[0]);
            if (level == 88 || level == 66) {
                continue;
            }
            String name = f.length > 1 ? f[1] : "FILLER";
            String rest = f.length > 2 ? f[2] : "";
            if (name.toUpperCase(Locale.ROOT).startsWith("PIC")) { // an unnamed item: 05 PIC X(3).
                rest = name + " " + rest;
                name = "FILLER";
            }
            out.add(new Entry(level, name.toUpperCase(Locale.ROOT), rest));
        }
        return out;
    }

    /**
     * Whether a copybook is in fixed format (columns 1-6 a sequence area, 7
     * the indicator, 8-72 the text): some line has six digits in columns
     * 1-6, or every line leaves columns 1-7 blank but for an indicator.
     * Otherwise it is free format, indented as it likes: "    05 A PIC X."
     * must not lose its level number to a sequence area.
     */
    static boolean fixedFormat(String[] lines) {
        boolean any = false;
        for (String l : lines) {
            if (l.isBlank()) {
                continue;
            }
            any = true;
            if (l.length() >= 7 && l.substring(0, 6).matches("\\d{6}")) {
                return true;
            }
        }
        if (!any) {
            return false;
        }
        for (String l : lines) {
            if (l.isBlank()) {
                continue;
            }
            if (l.length() < 8 || !l.substring(0, 6).isBlank() || " */-".indexOf(l.charAt(6)) < 0) {
                return false;
            }
        }
        return true;
    }

    /** Items from index i at levels deeper than parent, laid out from pos. */
    private static List<Item> children(List<Entry> es, int i, int depth, int[] pos, int parentLevel) throws ConnectorException.Invalid {
        List<Item> out = new ArrayList<>();
        int[] at = {i};
        while (at[0] < es.size() && es.get(at[0]).level() > parentLevel) {
            out.add(item(es, at, pos));
        }
        return out;
    }

    private static Item item(List<Entry> es, int[] at, int[] pos) throws ConnectorException.Invalid {
        Entry e = es.get(at[0]++);
        String rest = e.rest();
        boolean redefines = rest.toUpperCase(Locale.ROOT).contains("REDEFINES");
        String upper = rest.toUpperCase(Locale.ROOT);
        if (upper.matches(".*\\bOCCURS\\s+\\d+\\s+TO\\b.*") || upper.contains("DEPENDING")) {
            throw new ConnectorException.Invalid(e.name() + ": OCCURS ... DEPENDING ON is not supported: the record's length would vary; lay it out with the maximum count");
        }
        if (upper.matches(".*\\bSEPARATE\\b.*")) {
            throw new ConnectorException.Invalid(e.name() + ": SIGN ... SEPARATE is not supported");
        }
        if (upper.matches(".*\\bSYNC(HRONIZED)?\\b.*")) {
            throw new ConnectorException.Invalid(e.name() + ": SYNCHRONIZED is not supported: write the slack bytes as FILLER");
        }
        int occurs = 1;
        Matcher om = OCCURS.matcher(rest);
        if (om.find()) {
            occurs = Integer.parseInt(om.group(1));
            if (occurs < 1 || occurs > 10000) {
                throw new ConnectorException.Invalid(e.name() + ": OCCURS must be 1 to 10000");
            }
        }
        int start = pos[0];
        Matcher pm = PIC.matcher(rest);
        if (!pm.find()) {
            // A group: its children, at deeper levels.
            int[] inner = {start};
            List<Item> kids = new ArrayList<>();
            while (at[0] < es.size() && es.get(at[0]).level() > e.level()) {
                kids.add(item(es, at, inner));
            }
            if (kids.isEmpty()) {
                throw new ConnectorException.Invalid(e.name() + " has neither a PIC nor items under it");
            }
            int one = inner[0] - start;
            Item g = new Item(e.level(), e.name(), start, one, Kind.GROUP, 0, 0, false, occurs, kids, om.reset().find());
            if (!redefines) {
                pos[0] = start + one * occurs;
            }
            return redefines ? new Item(e.level(), e.name(), start, one, Kind.GROUP, 0, 0, false, 0, kids, false) : g;
        }
        String pic = pm.group(1).toUpperCase(Locale.ROOT).replaceAll("\\.$", "");
        Matcher um = USAGE.matcher(rest.substring(pm.end()) + " " + rest.substring(0, pm.start()));
        String usage = um.find() ? um.group(1).toUpperCase(Locale.ROOT) : "DISPLAY";
        String expanded = expand(pic, e.name());
        boolean signed = expanded.startsWith("S");
        String body = signed ? expanded.substring(1) : expanded;
        Kind kind;
        int digits = 0, scale = 0, len;
        if (body.matches("[XA]+")) {
            kind = Kind.TEXT;
            len = body.length();
            if (!usage.equals("DISPLAY")) {
                throw new ConnectorException.Invalid(e.name() + ": text cannot be " + usage);
            }
        } else if (body.matches("9*V?9*") && !body.isEmpty() && !body.equals("V")) {
            int v = body.indexOf('V');
            digits = body.replace("V", "").length();
            scale = v < 0 ? 0 : body.length() - v - 1;
            switch (usage) {
                case "COMP-3", "PACKED-DECIMAL", "COMPUTATIONAL-3" -> {
                    kind = Kind.PACKED;
                    len = digits / 2 + 1;
                }
                case "COMP", "COMP-4", "COMP-5", "BINARY", "COMPUTATIONAL" -> {
                    kind = Kind.BINARY;
                    len = digits <= 4 ? 2 : digits <= 9 ? 4 : 8;
                    if (digits > 18) {
                        throw new ConnectorException.Invalid(e.name() + ": a binary field holds at most 18 digits");
                    }
                }
                default -> {
                    kind = Kind.ZONED;
                    len = digits;
                }
            }
            if (digits > 31) {
                throw new ConnectorException.Invalid(e.name() + ": at most 31 digits");
            }
        } else {
            throw new ConnectorException.Invalid(e.name() + ": PIC " + pic + " is not supported (X, A, 9, S9, V9; edited pictures are not)");
        }
        Item it = new Item(e.level(), e.name(), start, len, kind, digits, scale, signed, redefines ? 0 : occurs, List.of(), om.reset().find());
        if (!redefines) {
            pos[0] = start + len * occurs;
        }
        return it;
    }

    /** X(3)9(2)V99 → XXX99V99. */
    private static String expand(String pic, String name) throws ConnectorException.Invalid {
        StringBuilder out = new StringBuilder();
        Matcher m = Pattern.compile("([XA9SVP])(?:\\((\\d+)\\))?").matcher(pic);
        int end = 0;
        while (m.find()) {
            if (m.start() != end) {
                throw new ConnectorException.Invalid(name + ": PIC " + pic + " is not supported");
            }
            int n = m.group(2) == null ? 1 : Integer.parseInt(m.group(2));
            if (n < 1 || n > 65535) {
                throw new ConnectorException.Invalid(name + ": PIC " + pic + " repeats " + n + " times");
            }
            out.append(String.valueOf(m.group(1).charAt(0)).repeat(n));
            end = m.end();
        }
        if (end != pic.length() || out.indexOf("P") >= 0) {
            throw new ConnectorException.Invalid(name + ": PIC " + pic + " is not supported");
        }
        return out.toString();
    }

    // ---- records ----

    /** Encodes a JSON object as a record; fields it lacks are spaces (text) or zero. */
    public byte[] encode(JsonNode doc) throws ConnectorException.Invalid {
        byte[] rec = new byte[length];
        fill(rec, 0, length);
        write(items, doc == null ? JSON.createObjectNode() : doc, rec, 0, "");
        return rec;
    }

    private void fill(byte[] rec, int from, int to) {
        byte space = " ".getBytes(charset)[0];
        Arrays.fill(rec, from, to, space);
    }

    private void write(List<Item> list, JsonNode doc, byte[] rec, int base, String path) throws ConnectorException.Invalid {
        for (Item it : list) {
            if (it.occurs() == 0) {
                continue; // a REDEFINES: the bytes of what it redefines
            }
            if (it.name().equals("FILLER")) {
                // Spaces, or zeros for a number: a host program reading
                // spaces as packed data would abend.
                for (int n = 0; n < it.occurs(); n++) {
                    int at = base + it.offset() + n * it.length();
                    if (it.group()) {
                        write(it.children(), JSON.createObjectNode(), rec, at - it.offset(), path);
                    } else {
                        zero(it, rec, at, 1);
                    }
                }
                continue;
            }
            JsonNode v = doc.get(it.name());
            String where = path + it.name();
            for (int n = 0; n < it.occurs(); n++) {
                JsonNode one = it.array() ? (v != null && v.isArray() ? v.get(n) : null) : v;
                if (it.array() && v != null && !v.isNull() && !v.isArray()) {
                    throw new ConnectorException.Invalid(where + " occurs " + it.occurs() + " times: give a list");
                }
                if (it.array() && v != null && v.size() > it.occurs()) {
                    throw new ConnectorException.Invalid(where + " occurs " + it.occurs() + " times, not " + v.size());
                }
                int at = base + it.offset() + n * it.length();
                if (it.group()) {
                    write(it.children(), one == null || one.isNull() ? JSON.createObjectNode() : one, rec, at - it.offset(), where + ".");
                    continue;
                }
                put(it, one, rec, at, where);
            }
        }
    }

    private void zero(Item it, byte[] rec, int at, int times) throws ConnectorException.Invalid {
        if (it.kind() != Kind.TEXT) {
            for (int n = 0; n < times; n++) {
                put(it, null, rec, at + n * it.length(), it.name());
            }
        }
    }

    private void put(Item it, JsonNode v, byte[] rec, int at, String where) throws ConnectorException.Invalid {
        if (v != null && (v.isContainerNode() || v.isBinary() || v.isPojo())) {
            throw new ConnectorException.Invalid(where + " is a single field: give it a " + (it.kind() == Kind.TEXT ? "text" : "number") + ", not " + v.getNodeType().toString().toLowerCase(Locale.ROOT));
        }
        if (it.kind() == Kind.TEXT) {
            String s = v == null || v.isNull() ? "" : v.asText();
            byte[] b;
            try {
                ByteBuffer bb = charset.newEncoder().onMalformedInput(CodingErrorAction.REPORT)
                        .onUnmappableCharacter(CodingErrorAction.REPORT).encode(CharBuffer.wrap(s));
                b = new byte[bb.remaining()];
                bb.get(b);
            } catch (CharacterCodingException e) {
                throw new ConnectorException.Invalid(where + ": \"" + s + "\" has characters code page " + charset.name() + " cannot hold");
            }
            if (b.length > it.length()) {
                throw new ConnectorException.Invalid(where + " holds " + it.length() + " characters, not " + b.length);
            }
            System.arraycopy(b, 0, rec, at, b.length);
            return;
        }
        BigDecimal d;
        try {
            d = v == null || v.isNull() || v.asText().isBlank() ? BigDecimal.ZERO : new BigDecimal(v.asText().trim());
        } catch (NumberFormatException e) {
            throw new ConnectorException.Invalid(where + " must be a number, not \"" + v.asText() + "\"");
        }
        if (d.signum() < 0 && !it.signed()) {
            throw new ConnectorException.Invalid(where + " is unsigned: " + d.toPlainString() + " cannot go in it");
        }
        BigInteger unscaled;
        try {
            unscaled = d.setScale(it.scale(), RoundingMode.UNNECESSARY).unscaledValue();
        } catch (ArithmeticException e) {
            throw new ConnectorException.Invalid(where + " has " + it.scale() + " decimals: " + d.toPlainString() + " would be rounded");
        }
        if (unscaled.abs().toString().length() > it.digits()) {
            throw new ConnectorException.Invalid(where + " holds " + it.digits() + " digits: " + d.toPlainString() + " does not fit");
        }
        switch (it.kind()) {
            case ZONED -> {
                String digits = String.format("%0" + it.digits() + "d", unscaled.abs());
                byte[] b = digits.getBytes(charset);
                if (it.signed()) {
                    // The sign is the last digit's zone: C positive, D negative (EBCDIC).
                    int last = b[b.length - 1] & 0x0F;
                    if (isEbcdic()) {
                        b[b.length - 1] = (byte) ((d.signum() < 0 ? 0xD0 : 0xC0) | last);
                    } else if (d.signum() < 0) {
                        b[b.length - 1] = (byte) (0x70 | last); // ASCII: p-y, as Micro Focus writes it
                    }
                }
                System.arraycopy(b, 0, rec, at, b.length);
            }
            case PACKED -> {
                String digits = String.format("%0" + (it.length() * 2 - 1) + "d", unscaled.abs());
                for (int k = 0; k < it.length(); k++) {
                    int hi = digits.charAt(2 * k) - '0';
                    int lo = k == it.length() - 1 ? (it.signed() ? (d.signum() < 0 ? 0xD : 0xC) : 0xF) : digits.charAt(2 * k + 1) - '0';
                    rec[at + k] = (byte) (hi << 4 | lo);
                }
            }
            case BINARY -> {
                long n = unscaled.longValueExact();
                for (int k = it.length() - 1; k >= 0; k--) {
                    rec[at + k] = (byte) n;
                    n >>= 8;
                }
            }
            default -> throw new IllegalStateException();
        }
    }

    /** Decodes a record as a JSON object. */
    public ObjectNode decode(byte[] rec) throws ConnectorException.Invalid {
        if (rec.length < length) {
            throw new ConnectorException.Invalid("the record is " + rec.length + " bytes; the copybook describes " + length);
        }
        ObjectNode out = JSON.createObjectNode();
        read(items, rec, 0, out, "");
        return out;
    }

    private void read(List<Item> list, byte[] rec, int base, ObjectNode out, String path) throws ConnectorException.Invalid {
        for (Item it : list) {
            if (it.occurs() == 0 || it.name().equals("FILLER")) {
                continue;
            }
            ArrayNode arr = it.array() ? out.putArray(it.name()) : null;
            for (int n = 0; n < it.occurs(); n++) {
                int at = base + it.offset() + n * it.length();
                if (it.group()) {
                    ObjectNode g = JSON.createObjectNode();
                    read(it.children(), rec, at - it.offset(), g, path + it.name() + ".");
                    if (arr != null) {
                        arr.add(g);
                    } else {
                        out.set(it.name(), g);
                    }
                    continue;
                }
                JsonNode v = get(it, rec, at, path + it.name());
                if (arr != null) {
                    arr.add(v);
                } else {
                    out.set(it.name(), v);
                }
            }
        }
    }

    private JsonNode get(Item it, byte[] rec, int at, String where) throws ConnectorException.Invalid {
        var f = JSON.getNodeFactory();
        switch (it.kind()) {
            case TEXT -> {
                return f.textNode(new String(rec, at, it.length(), charset).stripTrailing());
            }
            case ZONED -> {
                byte[] b = Arrays.copyOfRange(rec, at, at + it.length());
                if (new String(b, charset).isBlank()) {
                    return f.numberNode(BigDecimal.ZERO.setScale(it.scale()));
                }
                boolean neg = false;
                int lastZone = (b[b.length - 1] & 0xF0) >> 4;
                if (it.signed()) {
                    if (isEbcdic()) {
                        neg = lastZone == 0xD || lastZone == 0xB;
                        b[b.length - 1] = (byte) (0xF0 | (b[b.length - 1] & 0x0F));
                    } else if (lastZone == 0x7) {
                        neg = true;
                        b[b.length - 1] = (byte) (0x30 | (b[b.length - 1] & 0x0F));
                    }
                }
                String digits = new String(b, charset);
                if (digits.isBlank()) {
                    return f.numberNode(BigDecimal.ZERO.setScale(it.scale()));
                }
                if (!digits.matches("\\d+")) {
                    throw new ConnectorException.Invalid(where + " is not a zoned number: \"" + digits + "\"");
                }
                BigDecimal d = new BigDecimal(new BigInteger(digits), it.scale());
                return f.numberNode(neg ? d.negate() : d);
            }
            case PACKED -> {
                StringBuilder digits = new StringBuilder();
                for (int k = 0; k < it.length(); k++) {
                    int hi = (rec[at + k] & 0xF0) >> 4, lo = rec[at + k] & 0x0F;
                    digits.append((char) ('0' + hi));
                    if (k < it.length() - 1) {
                        digits.append((char) ('0' + lo));
                    } else {
                        if (hi > 9 || lo < 0xA) {
                            throw new ConnectorException.Invalid(where + " is not a packed number (no sign nibble)");
                        }
                        BigDecimal d = new BigDecimal(new BigInteger(digits.toString()), it.scale());
                        return f.numberNode(lo == 0xD || lo == 0xB ? d.negate() : d);
                    }
                    if (hi > 9 || lo > 9) {
                        throw new ConnectorException.Invalid(where + " is not a packed number");
                    }
                }
                throw new IllegalStateException();
            }
            case BINARY -> {
                long n = it.signed() ? rec[at] : rec[at] & 0xFF;
                for (int k = 1; k < it.length(); k++) {
                    n = n << 8 | rec[at + k] & 0xFF;
                }
                return f.numberNode(BigDecimal.valueOf(n, it.scale()));
            }
            default -> throw new IllegalStateException();
        }
    }

    private boolean isEbcdic() {
        return " ".getBytes(charset)[0] == 0x40;
    }

    /** A summary of the layout, for discovery and previews: name, offset, length, picture. */
    public ArrayNode describe() {
        ArrayNode out = JSON.createArrayNode();
        describe(items, out, "");
        return out;
    }

    private void describe(List<Item> list, ArrayNode out, String path) {
        for (Item it : list) {
            if (it.group()) {
                describe(it.children(), out, path + it.name() + ".");
                continue;
            }
            out.addObject().put("name", path + it.name()).put("offset", it.offset()).put("length", it.length())
                    .put("type", it.kind().name().toLowerCase(Locale.ROOT)).put("digits", it.digits()).put("scale", it.scale())
                    .put("occurs", it.occurs());
        }
    }
}
