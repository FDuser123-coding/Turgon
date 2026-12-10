**free
dcl-f ORDHDR keyed usage(*input);
dcl-pi ORDSTS;
  orderNo char(10);
  status char(1);
end-pi;
chain orderNo ORDHDR;
if %found(ORDHDR);
  status = ohStatus;
endif;
*inlr = *on;
