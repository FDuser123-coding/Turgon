package dev.turgon.connector.mainframe;

import java.lang.reflect.InvocationTargetException;
import java.lang.reflect.Method;

/**
 * Calls into IBM's client libraries by reflection: they are IBM's to license
 * and are mounted into the sidecar, so the connector compiles and ships
 * without them.
 */
final class Reflect {
    private Reflect() {}

    static boolean present(String... classes) {
        for (String c : classes) {
            try {
                Class.forName(c, false, Reflect.class.getClassLoader());
                return true;
            } catch (ClassNotFoundException e) {
                // try the next
            }
        }
        return false;
    }

    static Object create(String cls, Class<?>[] types, Object... args) throws Exception {
        try {
            return Class.forName(cls).getConstructor(types).newInstance(args);
        } catch (InvocationTargetException e) {
            throw unwrap(e);
        }
    }

    /** Calls the public method of that name taking these many arguments. */
    static Object call(Object target, String name, Object... args) throws Exception {
        for (Method m : target.getClass().getMethods()) {
            if (m.getName().equals(name) && m.getParameterCount() == args.length && fits(m.getParameterTypes(), args)) {
                try {
                    return m.invoke(target, args);
                } catch (InvocationTargetException e) {
                    throw unwrap(e);
                }
            }
        }
        throw new NoSuchMethodException(target.getClass().getName() + "." + name + "/" + args.length);
    }

    private static boolean fits(Class<?>[] types, Object[] args) {
        for (int i = 0; i < types.length; i++) {
            Class<?> t = types[i].isPrimitive() ? box(types[i]) : types[i];
            if (args[i] != null && !t.isInstance(args[i])) {
                return false;
            }
        }
        return true;
    }

    private static Class<?> box(Class<?> p) {
        return p == int.class ? Integer.class : p == long.class ? Long.class : p == boolean.class ? Boolean.class : p == byte.class ? Byte.class : Object.class;
    }

    private static Exception unwrap(InvocationTargetException e) {
        Throwable c = e.getCause();
        return c instanceof Exception x ? x : new RuntimeException(c);
    }
}
