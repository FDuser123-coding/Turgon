package com.ibm.as400.access;

/** Test stand-in for IBM Toolbox for Java's AS400: a system name only. */
public class AS400 {
    final String system;

    public AS400(String system, String user, String password) {
        if (!"TURGON".equals(user) || !"pw".equals(password)) {
            throw new IllegalArgumentException("CPF2204: user profile or password not valid");
        }
        this.system = system;
    }

    public void disconnectAllServices() {}
}
