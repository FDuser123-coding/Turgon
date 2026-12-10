000100* ORDCRT COMMAREA: an order in, its number out.
000200 01  ORDCRT-COMMAREA.
000300     05  ORD-REF            PIC X(20).
000400     05  CUST-NO            PIC 9(8).
000500     05  ORD-DATE           PIC 9(8).
000600     05  LINE-COUNT         PIC S9(4) COMP.
000700     05  ORD-LINE OCCURS 10 TIMES.
000800         10  ITEM-NO        PIC X(10).
000900         10  QTY            PIC S9(5)V9(3) COMP-3.
001000         10  PRICE          PIC S9(7)V99 COMP-3.
001100     05  ORDER-NO           PIC X(10).
001150     05  ORD-TOTAL          PIC S9(9)V99 COMP-3.
001200     05  RETURN-CODE        PIC XX.
001300         88  RC-OK          VALUE '00'.
001400     05  RETURN-MSG         PIC X(60).
