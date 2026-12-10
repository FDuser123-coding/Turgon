package com.ibm.as400.access;

/** Test stand-in for an entry read from a keyed data queue. */
public class KeyedDataQueueEntry {
    final byte[] data;

    KeyedDataQueueEntry(byte[] data) {
        this.data = data;
    }

    public byte[] getData() {
        return data;
    }
}
