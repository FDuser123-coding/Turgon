package com.ibm.as400.access;

import java.util.concurrent.TimeUnit;

/** Test stand-in for a keyed data queue: read waits on one key (EQ). */
public class KeyedDataQueue {
    final String path;

    public KeyedDataQueue(AS400 system, String path) {
        this.path = path;
    }

    public KeyedDataQueueEntry read(byte[] key, int wait, String searchType) throws InterruptedException {
        if (!"EQ".equals(searchType)) {
            throw new IllegalArgumentException("only EQ");
        }
        byte[] d = Queues.keyed(path, key).poll(wait, TimeUnit.SECONDS);
        return d == null ? null : new KeyedDataQueueEntry(d);
    }

    public void write(byte[] key, byte[] data) {
        Queues.keyed(path, key).add(data.clone());
    }

    public void clear(byte[] key) {
        Queues.keyed(path, key).clear();
    }
}
