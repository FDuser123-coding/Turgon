package com.ibm.as400.access;

/** Test stand-in for a FIFO data queue. */
public class DataQueue {
    final String path;

    public DataQueue(AS400 system, String path) {
        this.path = path;
    }

    public void write(byte[] data) {
        Queues.fifo(path).add(data.clone());
    }
}
