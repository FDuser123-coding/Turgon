package com.ibm.as400.access;

import java.util.Map;
import java.util.concurrent.BlockingQueue;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.LinkedBlockingQueue;

/** The in-memory data queues the stand-ins share, by IFS path. */
public final class Queues {
    public static final Map<String, BlockingQueue<byte[]>> FIFO = new ConcurrentHashMap<>();
    /** Keyed queues: path, then key (as hex), then the entries under it. */
    public static final Map<String, Map<String, BlockingQueue<byte[]>>> KEYED = new ConcurrentHashMap<>();

    public static BlockingQueue<byte[]> fifo(String path) {
        return FIFO.computeIfAbsent(path, p -> new LinkedBlockingQueue<>());
    }

    public static BlockingQueue<byte[]> keyed(String path, byte[] key) {
        return KEYED.computeIfAbsent(path, p -> new ConcurrentHashMap<>())
                .computeIfAbsent(java.util.HexFormat.of().formatHex(key), k -> new LinkedBlockingQueue<>());
    }

    public static void reset() {
        FIFO.clear();
        KEYED.clear();
    }

    private Queues() {}
}
