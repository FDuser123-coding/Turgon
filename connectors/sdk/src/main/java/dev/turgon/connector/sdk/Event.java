package dev.turgon.connector.sdk;

import com.fasterxml.jackson.databind.JsonNode;

/**
 * A business event read from the system.
 *
 * @param id unique within the source and stable across re-reads
 * @param position orders events within the source; the worker's cursor stores it
 * @param skip a position read past without an event to start (items a filter left out): the
 *     worker moves its cursor there and starts nothing
 */
public record Event(String id, long position, String name, JsonNode payload, boolean skip) {
    public Event(String id, long position, String name, JsonNode payload) {
        this(id, position, name, payload, false);
    }

    /** A position read past with nothing to start. */
    public static Event skipTo(long position, String name) {
        return new Event("", position, name, null, true);
    }
}
